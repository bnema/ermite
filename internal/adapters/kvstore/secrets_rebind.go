// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

const (
	secretsByIDKey = "meta/secrets-by-id"
	repoSecretKeys = secretPrefix + "r/"
	envSecretKeys  = secretPrefix + "e/"
)

var _ ports.SecretsRebindStore = (*Settings)(nil)

// SecretsBoundToID reports whether the startup re-seal pass completed.
func (s *Settings) SecretsBoundToID(ctx context.Context) (bool, error) {
	_, ok := s.db.Get(ctx, []byte(secretsByIDKey))
	return ok, errors.Join(ctx.Err(), s.db.Err())
}

// HasRepoSecrets checks for repository or environment records, without
// decoding any ciphertext. Legacy orphan keys left by schema 18 have no ID.
func (s *Settings) HasRepoSecrets(ctx context.Context) (bool, error) {
	snap := s.db.Snapshot(ctx)
	ok := holdsAny(ctx, snap, []string{repoSecretKeys + repoScopeMarker, envSecretKeys + repoScopeMarker})
	return ok, errors.Join(ctx.Err(), s.db.Err())
}

// RepoSecretsForRebind scans ID-keyed repo and environment secrets. Legacy
// orphan keys are not reachable, and fenced repositories cannot be written.
func (s *Settings) RepoSecretsForRebind(ctx context.Context) iter.Seq2[ports.SecretRebindRecord, error] {
	return func(yield func(ports.SecretRebindRecord, error) bool) {
		if err := s.scanRepoSecrets(ctx, yield); err != nil {
			yield(ports.SecretRebindRecord{}, err)
		}
	}
}

func (s *Settings) scanRepoSecrets(ctx context.Context, yield func(ports.SecretRebindRecord, error) bool) error {
	snap := s.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, repoSecretKeys+repoScopeMarker, envSecretKeys+repoScopeMarker)
	if err != nil {
		return err
	}
	if len(bad) != 0 {
		return fmt.Errorf("decode %s: %w", bad[0].key, bad[0].err)
	}
	for _, prefix := range []string{repoSecretKeys, envSecretKeys} {
		for key, item := range snap.Prefix(ctx, []byte(prefix+repoScopeMarker)) {
			if err := ctx.Err(); err != nil {
				return err
			}
			sc, rest, ok := cutScope(key, prefix)
			if !ok {
				return fmt.Errorf("invalid repository secret key %q", key)
			}
			if repoFenced(ctx, snap, sc) {
				continue
			}
			record, err := decodeSecretForRebind(key, prefix, sc.id(), rest, names[sc], item)
			if err != nil {
				return err
			}
			if !yield(record, nil) {
				return nil
			}
		}
	}
	return errors.Join(ctx.Err(), s.db.Err())
}

func decodeSecretForRebind(key []byte, prefix string, id domain.RepoID, rest string, repo domain.RepoName, item kv.Item) (ports.SecretRebindRecord, error) {
	kind, envKey, name := domain.ScopeKindRepo, "", rest
	if prefix == envSecretKeys {
		kind = domain.ScopeKindEnvironment
		envKey, name, _ = strings.Cut(rest, "/")
		if envKey == "" {
			return ports.SecretRebindRecord{}, fmt.Errorf("invalid environment secret key %q", key)
		}
	}
	if id == "" || repo.IsZero() || name == "" {
		return ports.SecretRebindRecord{}, fmt.Errorf("invalid repository secret key %q", key)
	}
	var pb storagepb.SecretRecord
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return ports.SecretRebindRecord{}, fmt.Errorf("decode secret %q: %w", key, err)
	}
	return ports.SecretRebindRecord{
		SealedSecret: ports.SealedSecret{RepoID: id, Name: name, Sealed: pb.GetSealed(), UpdatedAt: decodeTime(pb.GetUpdatedAt())},
		Kind:         kind, Repo: repo, EnvKey: envKey, Version: item.Version,
	}, nil
}

// ReplaceSecretCiphertext rewrites only the sealed bytes at the version read.
func (s *Settings) ReplaceSecretCiphertext(ctx context.Context, secret ports.SecretRebindRecord, sealed []byte) error {
	var b kv.Batch
	sc, err := guardRepoScope(ctx, s.db, &b, secret.Repo)
	if err != nil {
		return err
	}
	if sc.id() != secret.RepoID {
		return domain.ErrNotFound
	}
	key := rebindSecretKey(sc, secret)
	item, ok := s.db.Get(ctx, key)
	if !ok || item.Version != secret.Version {
		return domain.ErrConflict
	}
	var pb storagepb.SecretRecord
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return fmt.Errorf("decode secret %q: %w", key, err)
	}
	pb.Sealed = sealed
	b.RequireVersion(key, secret.Version)
	b.Put(key, mustMarshal(&pb))
	if _, err := s.db.Apply(ctx, &b); errors.Is(err, kv.ErrConflict) {
		return domain.ErrConflict
	} else if err != nil {
		return fmt.Errorf("replace secret ciphertext: %w", err)
	}
	return nil
}

func rebindSecretKey(sc repoScope, secret ports.SecretRebindRecord) []byte {
	if secret.Kind == domain.ScopeKindEnvironment {
		return []byte(sc.prefix(envSecretKeys) + secret.EnvKey + "/" + secret.Name)
	}
	return []byte(sc.prefix(repoSecretKeys) + secret.Name)
}

// MarkSecretsBoundToID persists completion after all ciphertext writes.
func (s *Settings) MarkSecretsBoundToID(ctx context.Context) error {
	var b kv.Batch
	b.Put([]byte(secretsByIDKey), nil)
	_, err := s.db.Apply(ctx, &b)
	return err
}
