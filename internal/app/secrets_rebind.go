// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"fmt"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/adapters/secretbox"
	"bnema.dev/ermite/internal/config"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/usecase"
)

// setupCISettings checks the key and finishes the re-seal pass before any
// listeners or background services start. The sealer also serves mirrors and OIDC.
func (f *forge) setupCISettings(ctx context.Context, cfg config.Config, store *kvstore.Store, clock ports.Clock) (ports.SecretSealer, error) {
	var sealer ports.SecretSealer // a nil *secretbox.Box must not become a non-nil interface
	if cfg.SecretsKey != nil {
		box, err := secretbox.New(cfg.SecretsKey)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", config.EnvSecretsKey, err)
		}
		sealer = box
	}
	settings := store.Settings()
	var err error
	f.Settings, err = usecase.NewCISettings(ctx, store, settings, sealer, clock)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", config.EnvSecretsKey, err)
	}
	if err := rebindSecrets(ctx, settings, sealer); err != nil {
		return nil, fmt.Errorf("bind CI secrets to repository IDs: %w", err)
	}
	return sealer, nil
}

// rebindSecrets runs before serving and after the sealer's key check. Each
// successful rewrite is durable on its own: a restart skips secrets that
// already open with the new binding.
func rebindSecrets(ctx context.Context, store ports.SecretsRebindStore, sealer ports.SecretSealer) error {
	done, err := store.SecretsBoundToID(ctx)
	if err != nil || done {
		return err
	}
	if sealer == nil {
		has, err := store.HasRepoSecrets(ctx)
		if err != nil {
			return err
		}
		if has {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Msg("repository and environment secrets cannot be re-bound until ERMITE_SECRETS_KEY is configured")
			return nil
		}
	} else {
		for secret, err := range store.RepoSecretsForRebind(ctx) {
			if err != nil {
				return err
			}
			if err := rebindSecret(ctx, store, sealer, secret); err != nil {
				return err
			}
		}
	}
	return store.MarkSecretsBoundToID(ctx)
}

func rebindSecret(ctx context.Context, store ports.SecretsRebindStore, sealer ports.SecretSealer, secret ports.SecretRebindRecord) error {
	aad := domain.SecretAADByID(secret.Kind, secret.RepoID, secret.EnvKey, secret.Name)
	if _, err := sealer.Open(secret.Sealed, aad); err == nil {
		return nil
	}
	legacyAAD := domain.SecretAADByName(secret.Kind, secret.Repo, secret.EnvKey, secret.Name)
	plain, err := sealer.Open(secret.Sealed, legacyAAD)
	if err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Warn().Str("scope", domain.SecretScopeKeyByName(secret.Kind, secret.Repo, secret.EnvKey)).Str("name", secret.Name).
			Msg("a stored secret does not open: skipping re-bind")
		return nil
	}
	if err := store.ReplaceSecretCiphertext(ctx, secret, sealer.Seal(plain, aad)); err != nil {
		return fmt.Errorf("replace secret %s of %s: %w", secret.Name, secret.Repo, err)
	}
	return nil
}
