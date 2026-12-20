// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the secrets, variables and environments of CI. <where> is "i",
// "r/<scope>" or "e/<scope>/<environment>", <scope> that of the repository
// (repoScope) and the environment lower-cased and path-escaped
// (domain.EnvironmentKey). Names are upper case and hold letters, digits and
// "_", so a key never runs into another scope's. The sealed values stay bound
// to the repository ID (domain.SecretAADByID).
//
//	secret/<where>/<NAME>         SecretRecord (the value sealed, see secretbox)
//	var/<where>/<NAME>            VariableRecord
//	env/<scope>/<environment>     EnvironmentRecord
//	secretskey                    the key check of ERMITE_SECRETS_KEY
//
// Writes under a repository guard its key (guardRepoIDScope), like the merge
// requests and the CI runs, so a deleted repository leaves nothing behind.
// Writes in an environment scope also require the environment record at the
// version they read, so deleting the environment cannot leave a stray value.
const (
	secretPrefix    = "secret/"
	variablePrefix  = "var/"
	envPrefix       = "env/"
	secretsKeyCheck = "secretskey"
)

// afterSettingsSnapshot is a test hook: it runs between the snapshot of
// DeleteEnvironment and its batch, to write in that window.
var afterSettingsSnapshot func()

// Settings is the ermite-kv backed ports.CISettingsStore. It shares the
// database of the Store it comes from.
type Settings struct {
	db *kv.DB
}

var _ ports.CISettingsStore = (*Settings)(nil)

// Settings returns the CI settings store over the same database. It is valid
// until the Store is closed.
func (s *Store) Settings() *Settings { return &Settings{db: s.db} }

// settingWhere is the <where> of the keys of scope, sc the scope of its
// repository (unused for the instance).
func settingWhere(scope domain.SettingsScope, sc repoScope) string {
	switch scope.Kind {
	case domain.ScopeKindRepo:
		return "r/" + string(sc)
	case domain.ScopeKindEnvironment:
		return "e/" + string(sc) + "/" + domain.EnvironmentKey(scope.Env)
	}
	return "i"
}
func settingKey(prefix, where, name string) []byte {
	return []byte(prefix + where + "/" + name)
}
func settingPrefix(prefix, where string) string {
	return prefix + where + "/"
}
func envKey(sc repoScope, name string) []byte {
	return []byte(envRepoPrefix(sc) + domain.EnvironmentKey(name))
}
func envRepoPrefix(sc repoScope) string { return sc.prefix(envPrefix) }

// BindSecretsKey stores the key check when there is none and compares it
// otherwise.
//
//hexcheck:ignore suspicious-business-logic-in-adapter initializes or compares the persisted encryption-key check with compare-and-swap retries
func (s *Settings) BindSecretsKey(ctx context.Context, check []byte) error {
	key := []byte(secretsKeyCheck)
	for range updateAttempts {
		item, ok := s.db.Get(ctx, key)
		if ok {
			if !bytes.Equal(item.Value, check) {
				return domain.ErrSecretsKeyMismatch
			}
			return nil
		}
		var b kv.Batch
		b.RequireAbsent(key)
		b.Put(key, check)
		if _, err := s.db.Apply(ctx, &b); err != nil {
			if errors.Is(err, kv.ErrConflict) {
				continue // written meanwhile: compare it
			}
			return fmt.Errorf("store the secrets key check: %w", err)
		}
		return nil
	}
	return errors.New("store the secrets key check: concurrent initialization did not settle")
}

// stage makes the batch depend on the scope: the repository of scope
// expected, the one the write was authorized on, is guarded by its ID
// (guardRepoIDScope; the name of the scope does not matter) and, for an
// environment, its record is required at the version read. It returns the
// <where> of the keys of the scope.
//
//hexcheck:ignore suspicious-business-logic-in-adapter validates a settings scope and adds repository and environment existence/version preconditions to a storage batch
func (s *Settings) stage(ctx context.Context, b *kv.Batch, scope domain.SettingsScope, expected repoScope) (string, error) {
	if !scope.Valid() {
		return "", fmt.Errorf("%w: scope", domain.ErrInvalid)
	}
	if scope.Kind == domain.ScopeKindInstance {
		return settingWhere(scope, ""), nil
	}
	sc, err := guardRepoIDScope(ctx, s.db, b, expected.id())
	if err != nil {
		return "", err
	}
	if scope.Kind == domain.ScopeKindEnvironment {
		item, ok := s.db.Get(ctx, envKey(sc, scope.Env))
		if !ok {
			return "", domain.ErrNotFound
		}
		b.RequireVersion(envKey(sc, scope.Env), item.Version)
	}
	return settingWhere(scope, sc), nil
}

// write applies build's batch, staged for the scope, again when a concurrent
// write of the repository made it conflict. build gets the <where> of the
// keys of the scope.
func (s *Settings) write(ctx context.Context, scope domain.SettingsScope, expected repoScope, what string, build func(b *kv.Batch, where string) error) error {
	for range updateAttempts {
		var b kv.Batch
		where, err := s.stage(ctx, &b, scope, expected)
		if err != nil {
			return err
		}
		if err := build(&b, where); err != nil {
			return err
		}
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		return nil
	}
	return fmt.Errorf("%s: %w", what, domain.ErrConflict)
}

// PutSecret implements ports.CISettingsStore.
func (s *Settings) PutSecret(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID, name string, sealed []byte, at time.Time) (domain.Secret, error) {
	val := mustMarshal(&storagepb.SecretRecord{Sealed: sealed, UpdatedAt: encodeTime(at)})
	err := s.write(ctx, scope, scopeOf(repoID), "store secret", func(b *kv.Batch, where string) error {
		b.Put(settingKey(secretPrefix, where, name), val)
		return nil
	})
	if err != nil {
		return domain.Secret{}, err
	}
	return domain.Secret{Name: name, UpdatedAt: at}, nil
}

// ListSealedSecrets implements ports.CISettingsStore.
func (s *Settings) ListSealedSecrets(ctx context.Context, scope domain.SettingsScope) ([]ports.SealedSecret, domain.RepoID, error) {
	return s.listSealedSecrets(ctx, scope, "")
}

func (s *Settings) ListJobSecrets(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID) ([]ports.SealedSecret, domain.RepoID, error) {
	return s.listSealedSecrets(ctx, scope, scopeOf(repoID))
}

func (s *Settings) listSealedSecrets(ctx context.Context, scope domain.SettingsScope, expected repoScope) ([]ports.SealedSecret, domain.RepoID, error) {
	snap := s.db.Snapshot(ctx)
	sc, err := s.existsIn(ctx, snap, scope, expected)
	if err != nil {
		return nil, "", err
	}
	prefix := settingPrefix(secretPrefix, settingWhere(scope, sc))
	var out []ports.SealedSecret
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		var pb storagepb.SecretRecord
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return nil, "", fmt.Errorf("decode secret %s: %w", key, err)
		}
		out = append(out, ports.SealedSecret{RepoID: sc.id(), Name: strings.TrimPrefix(string(key), prefix), Sealed: pb.GetSealed(), UpdatedAt: decodeTime(pb.GetUpdatedAt())})
	}
	return out, sc.id(), nil
}

// GetSealedSecret implements ports.CISettingsStore.
func (s *Settings) GetSealedSecret(ctx context.Context, scope domain.SettingsScope, name string) (ports.SealedSecret, error) {
	return s.getSealedSecret(ctx, scope, "", name)
}

func (s *Settings) GetJobSecret(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID, name string) (ports.SealedSecret, error) {
	return s.getSealedSecret(ctx, scope, scopeOf(repoID), name)
}

func (s *Settings) getSealedSecret(ctx context.Context, scope domain.SettingsScope, expected repoScope, name string) (ports.SealedSecret, error) {
	snap := s.db.Snapshot(ctx)
	sc, err := s.existsIn(ctx, snap, scope, expected)
	if err != nil {
		return ports.SealedSecret{}, err
	}
	item, ok := snap.Get(ctx, settingKey(secretPrefix, settingWhere(scope, sc), name))
	if !ok {
		return ports.SealedSecret{}, domain.ErrNotFound
	}
	var pb storagepb.SecretRecord
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return ports.SealedSecret{}, fmt.Errorf("decode secret %s: %w", name, err)
	}
	return ports.SealedSecret{RepoID: sc.id(), Name: name, Sealed: pb.GetSealed(), UpdatedAt: decodeTime(pb.GetUpdatedAt())}, nil
}

// existsIn checks on a snapshot that the scope exists, so a listing and its
// check agree, and returns the repository scope in that snapshot.
//
//hexcheck:ignore suspicious-business-logic-in-adapter validates a settings scope and checks repository and environment keys in the same snapshot as a listing
func (s *Settings) existsIn(ctx context.Context, snap *kv.Snapshot, scope domain.SettingsScope, expected repoScope) (repoScope, error) {
	if !scope.Valid() {
		return "", fmt.Errorf("%w: scope", domain.ErrInvalid)
	}
	if scope.Kind == domain.ScopeKindInstance {
		return "", nil
	}
	sc, err := s.scopeIn(ctx, snap, scope.Repo, expected)
	if err != nil {
		return "", err
	}
	if scope.Kind == domain.ScopeKindEnvironment {
		if _, ok := snap.Get(ctx, envKey(sc, scope.Env)); !ok {
			return "", domain.ErrNotFound
		}
	}
	return sc, nil
}

// scopeIn is the scope of the repository of a settings scope in snap: the
// repository of scope expected, found by its ID (the name of the settings
// scope does not matter), or ports.ErrStaleSettingsRepository when no
// repository has that ID any more; with no expected scope, the repository
// named repo.
func (s *Settings) scopeIn(ctx context.Context, snap *kv.Snapshot, repo domain.RepoName, expected repoScope) (repoScope, error) {
	if expected == "" {
		sc, _, err := repoScopeOf(ctx, snap, repo)
		return sc, err
	}
	sc, _, _, err := repoRecordOf(ctx, snap, expected.id())
	if errors.Is(err, domain.ErrNotFound) {
		return "", ports.ErrStaleSettingsRepository
	}
	return sc, err
}

// DeleteSecret implements ports.CISettingsStore.
func (s *Settings) DeleteSecret(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID, name string) error {
	return s.deleteOne(ctx, scope, scopeOf(repoID), secretPrefix, name, "delete secret")
}

func (s *Settings) deleteOne(ctx context.Context, scope domain.SettingsScope, expected repoScope, prefix, name, what string) error {
	return s.write(ctx, scope, expected, what, func(b *kv.Batch, where string) error {
		key := settingKey(prefix, where, name)
		item, ok := s.db.Get(ctx, key)
		if !ok {
			return domain.ErrNotFound
		}
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		return nil
	})
}

// PutVariable implements ports.CISettingsStore.
func (s *Settings) PutVariable(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID, name, value string, at time.Time) (domain.Variable, error) {
	val := mustMarshal(&storagepb.VariableRecord{Value: value, UpdatedAt: encodeTime(at)})
	err := s.write(ctx, scope, scopeOf(repoID), "store variable", func(b *kv.Batch, where string) error {
		b.Put(settingKey(variablePrefix, where, name), val)
		return nil
	})
	if err != nil {
		return domain.Variable{}, err
	}
	return domain.Variable{Name: name, Value: value, UpdatedAt: at}, nil
}

func decodeVariable(name string, val []byte) (domain.Variable, error) {
	var pb storagepb.VariableRecord
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.Variable{}, fmt.Errorf("decode variable %s: %w", name, err)
	}
	return domain.Variable{Name: name, Value: pb.GetValue(), UpdatedAt: decodeTime(pb.GetUpdatedAt())}, nil
}

// GetVariable implements ports.CISettingsStore.
func (s *Settings) GetVariable(ctx context.Context, scope domain.SettingsScope, name string) (domain.Variable, error) {
	snap := s.db.Snapshot(ctx)
	sc, err := s.existsIn(ctx, snap, scope, "")
	if err != nil {
		return domain.Variable{}, err
	}
	item, ok := snap.Get(ctx, settingKey(variablePrefix, settingWhere(scope, sc), name))
	if !ok {
		return domain.Variable{}, domain.ErrNotFound
	}
	return decodeVariable(name, item.Value)
}

// ListVariables implements ports.CISettingsStore.
func (s *Settings) ListVariables(ctx context.Context, scope domain.SettingsScope) ([]domain.Variable, error) {
	return s.listVariables(ctx, scope, "")
}

func (s *Settings) ListJobVariables(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID) ([]domain.Variable, error) {
	return s.listVariables(ctx, scope, scopeOf(repoID))
}

func (s *Settings) listVariables(ctx context.Context, scope domain.SettingsScope, expected repoScope) ([]domain.Variable, error) {
	snap := s.db.Snapshot(ctx)
	sc, err := s.existsIn(ctx, snap, scope, expected)
	if err != nil {
		return nil, err
	}
	prefix := settingPrefix(variablePrefix, settingWhere(scope, sc))
	var out []domain.Variable
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		v, err := decodeVariable(strings.TrimPrefix(string(key), prefix), item.Value)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

// DeleteVariable implements ports.CISettingsStore.
func (s *Settings) DeleteVariable(ctx context.Context, scope domain.SettingsScope, repoID domain.RepoID, name string) error {
	return s.deleteOne(ctx, scope, scopeOf(repoID), variablePrefix, name, "delete variable")
}

func decodeEnvironment(val []byte, repo domain.RepoName) (domain.Environment, error) {
	var pb storagepb.EnvironmentRecord
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.Environment{}, fmt.Errorf("decode environment: %w", err)
	}
	return domain.Environment{Repo: repo, Name: pb.GetName(), CreatedAt: decodeTime(pb.GetCreatedAt())}, nil
}

// CreateEnvironment implements ports.CISettingsStore.
func (s *Settings) CreateEnvironment(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, name string, at time.Time) (domain.Environment, error) {
	for range updateAttempts {
		var b kv.Batch
		sc, err := guardRepoIDScope(ctx, s.db, &b, repoID)
		if err != nil {
			return domain.Environment{}, err
		}
		key := envKey(sc, name)
		if item, ok := s.db.Get(ctx, key); ok {
			return decodeEnvironment(item.Value, repo)
		}
		b.RequireAbsent(key)
		b.Put(key, mustMarshal(&storagepb.EnvironmentRecord{Repo: repo.String(), Name: name, CreatedAt: encodeTime(at)}))
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue // created or the repository written meanwhile: look again
		}
		if err != nil {
			return domain.Environment{}, fmt.Errorf("create environment: %w", err)
		}
		return domain.Environment{Repo: repo, Name: name, CreatedAt: at}, nil
	}
	return domain.Environment{}, fmt.Errorf("create environment: %w", domain.ErrConflict)
}

// ListEnvironments implements ports.CISettingsStore.
func (s *Settings) ListEnvironments(ctx context.Context, id domain.RepoID) ([]domain.Environment, error) {
	snap := s.db.Snapshot(ctx)
	sc, repo, err := scopeByID(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	var out []domain.Environment
	for _, item := range snap.Prefix(ctx, []byte(envRepoPrefix(sc))) {
		e, err := decodeEnvironment(item.Value, repo)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// DeleteEnvironment implements ports.CISettingsStore.
func (s *Settings) DeleteEnvironment(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, name string) error {
	scope := domain.EnvironmentScope(repo, name)
	for range updateAttempts {
		snap := s.db.Snapshot(ctx)
		// The repository record is read from the same snapshot as the keys
		// listed below, then required at that version and rewritten, as
		// Store.Delete does: a value written after the snapshot rewrote the
		// record (guardRepoIDScope), so this batch conflicts and lists again.
		sc, cur, repoItem, err := repoRecordOf(ctx, snap, repoID)
		if err != nil {
			return err
		}
		key := envKey(sc, name)
		where := settingWhere(scope, sc)
		item, ok := snap.Get(ctx, key)
		if !ok {
			return domain.ErrNotFound
		}
		if afterSettingsSnapshot != nil {
			afterSettingsSnapshot()
		}
		var b kv.Batch
		guardRepoItem(&b, cur, sc, repoItem)
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		for _, p := range []string{settingPrefix(secretPrefix, where), settingPrefix(variablePrefix, where)} {
			for k := range snap.Prefix(ctx, []byte(p)) {
				b.Delete(slices.Clone(k))
			}
		}
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete environment: %w", err)
		}
		return nil
	}
	return fmt.Errorf("delete environment: %w", domain.ErrConflict)
}
