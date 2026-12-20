// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"context"
	"iter"

	"bnema.dev/ermite/internal/domain"
)

// SecretRebindRecord carries the data needed to open both bindings, all read
// from the same snapshot. EnvKey is already escaped. Version identifies the
// exact record read, not the repository's version.
type SecretRebindRecord struct {
	SealedSecret
	Kind    domain.SettingsScopeKind
	Repo    domain.RepoName
	EnvKey  string
	Version uint64
}

// SecretsBinding tells whether the CI secrets are bound to repository IDs:
// until they are, a rename would leave the name-sealed ones unreadable.
// *kvstore.Settings implements it.
type SecretsBinding interface {
	// SecretsBoundToID reports that the startup re-seal pass completed.
	SecretsBoundToID(ctx context.Context) (bool, error)
}

// SecretsRebindStore supports rebinding name-sealed CI secrets at startup,
// before requests can read or write them.
type SecretsRebindStore interface {
	// SecretsBoundToID reports that the pass completed, not that every secret
	// opened. Secrets that failed both bindings stay stored but unavailable to
	// jobs, are not retried after completion, and must be replaced.
	SecretsBoundToID(ctx context.Context) (bool, error)
	HasRepoSecrets(ctx context.Context) (bool, error)
	RepoSecretsForRebind(ctx context.Context) iter.Seq2[SecretRebindRecord, error]
	// ReplaceSecretCiphertext requires the version read and preserves metadata.
	ReplaceSecretCiphertext(ctx context.Context, secret SecretRebindRecord, sealed []byte) error
	MarkSecretsBoundToID(ctx context.Context) error
}
