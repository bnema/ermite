// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

var _ ports.MirrorStore = (*Store)(nil)
var _ ports.MirrorKeyStore = (*Store)(nil)

// Key layout of the mirror records. <scope> is that of the repository
// (repoScope): a rename leaves them where they are.
//
//	mirror/config              MirrorGlobal
//	mirror/repo/<scope>        MirrorRepo
//	mirror/state/<scope>       MirrorState
//	mirror/snapshot/<scope>    MirrorSnapshot
const mirrorConfigKey = "mirror/config"
const mirrorRepoPrefix = "mirror/repo/"
const mirrorStatePrefix = "mirror/state/"
const mirrorSnapshotPrefix = "mirror/snapshot/"

// readMirrorGlobal reads the record of a global key: mirrorConfigKey or
// domain.MirrorKeyPath.
func (s *Store) readMirrorGlobal(ctx context.Context, key string, pb proto.Message) error {
	item, ok := s.db.Get(ctx, []byte(key))
	if !ok {
		return domain.ErrNotFound
	}
	return decodeMirror(item, pb)
}

// readMirrorRepo reads the record <prefix><scope> of the repository from one
// snapshot. A repository that does not exist has no record:
// domain.ErrNotFound; a zero name is domain.ErrInvalidName.
func (s *Store) readMirrorRepo(ctx context.Context, prefix string, repo domain.RepoName, pb proto.Message) error {
	if repo.IsZero() {
		return fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	snap := s.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if err != nil {
		return err
	}
	if !found {
		return domain.ErrNotFound
	}
	item, ok := snap.Get(ctx, sc.key(prefix))
	if !ok {
		return domain.ErrNotFound
	}
	return decodeMirror(item, pb)
}

func decodeMirror(item kv.Item, pb proto.Message) error {
	if err := proto.Unmarshal(item.Value, pb); err != nil {
		return fmt.Errorf("decode mirror record: %w", err)
	}
	return nil
}

// writeMirrorGlobal writes the global record mirrorConfigKey.
func (s *Store) writeMirrorGlobal(ctx context.Context, pb proto.Message) error {
	val, err := marshalMirror(pb)
	if err != nil {
		return err
	}
	var b kv.Batch
	b.Put([]byte(mirrorConfigKey), val)
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("store mirror record: %w", err)
	}
	return nil
}

// writeMirrorRepo writes the record <prefix><scope> of the repository, under
// the scope of the repository record the batch guards. A retry never moves to
// another repository: once the name names another ID than the first attempt
// read, it is domain.ErrConflict. A zero name is domain.ErrInvalidName.
func (s *Store) writeMirrorRepo(ctx context.Context, prefix string, repo domain.RepoName, pb proto.Message) error {
	if repo.IsZero() {
		return fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	val, err := marshalMirror(pb)
	if err != nil {
		return err
	}
	var pin scopePin
	for range updateAttempts {
		var b kv.Batch
		sc, err := guardRepoScope(ctx, s.db, &b, repo)
		if err != nil {
			return err
		}
		if !pin.hold(sc) {
			return fmt.Errorf("store mirror record of %q: %w", repo, domain.ErrConflict)
		}
		b.Put(sc.key(prefix), val)
		if afterScopeResolved != nil {
			afterScopeResolved()
		}
		_, err = s.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("store mirror record: %w", err)
		}
		return nil
	}
	return domain.ErrConflict
}

// marshalMirror refuses what protobuf cannot encode: a status detail comes from remote output
// and may hold invalid UTF-8, which would make mustMarshal panic.
func marshalMirror(pb proto.Message) ([]byte, error) {
	val, err := proto.MarshalOptions{Deterministic: true}.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("%w: mirror record is not valid UTF-8", domain.ErrInvalid)
	}
	return val, nil
}

func (s *Store) GetGlobal(ctx context.Context) (domain.MirrorGlobalConfig, error) {
	var pb storagepb.MirrorGlobal
	err := s.readMirrorGlobal(ctx, mirrorConfigKey, &pb)
	if errors.Is(err, domain.ErrNotFound) {
		err = nil
	}
	return domain.MirrorGlobalConfig{Enabled: pb.Enabled, URLTemplate: pb.UrlTemplate, Cron: pb.Cron, AllBranches: pb.AllBranches, UpdatedAt: decodeTime(pb.UpdatedAt)}, err
}
func (s *Store) PutGlobal(ctx context.Context, g domain.MirrorGlobalConfig) error {
	return s.writeMirrorGlobal(ctx, &storagepb.MirrorGlobal{Enabled: g.Enabled, UrlTemplate: g.URLTemplate, Cron: g.Cron, AllBranches: g.AllBranches, UpdatedAt: encodeTime(g.UpdatedAt)})
}
func decodeMirrorRepo(repo domain.RepoName, pb *storagepb.MirrorRepo) domain.MirrorRepoConfig {
	return domain.MirrorRepoConfig{Repo: repo, URL: pb.Url, Cron: pb.Cron, AllBranches: pb.AllBranches, Excluded: pb.Excluded, UpdatedAt: decodeTime(pb.UpdatedAt)}
}
func (s *Store) GetRepoConfig(ctx context.Context, repo domain.RepoName) (domain.MirrorRepoConfig, error) {
	var pb storagepb.MirrorRepo
	err := s.readMirrorRepo(ctx, mirrorRepoPrefix, repo, &pb)
	return decodeMirrorRepo(repo, &pb), err
}
func (s *Store) PutRepoConfig(ctx context.Context, c domain.MirrorRepoConfig) error {
	return s.writeMirrorRepo(ctx, mirrorRepoPrefix, c.Repo, &storagepb.MirrorRepo{Url: c.URL, Cron: c.Cron, AllBranches: c.AllBranches, Excluded: c.Excluded, UpdatedAt: encodeTime(c.UpdatedAt)})
}
// DeleteRepoConfig deletes the config of the repository. A repository that
// does not exist has none: Delete removed it with the repository.
func (s *Store) DeleteRepoConfig(ctx context.Context, repo domain.RepoName) error {
	if repo.IsZero() {
		return fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	sc, found, err := lookupScope(ctx, s.db.Snapshot(ctx), repo)
	if err != nil || !found {
		return err
	}
	var b kv.Batch
	b.Delete(sc.key(mirrorRepoPrefix))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("delete mirror config: %w", err)
	}
	return nil
}

// mirrorRecords yields, for each record under prefix (<prefix><scope>) of the
// snapshot, the name of its repository through the repo/ records of the same
// snapshot. A record of a scope no repository has is skipped; a repo/ record
// that does not decode is logged and its records skipped.
func (s *Store) mirrorRecords(ctx context.Context, prefix, scan string) iter.Seq2[domain.RepoName, kv.Item] {
	return func(yield func(domain.RepoName, kv.Item) bool) {
		snap := s.db.Snapshot(ctx)
		names, bad := repoNamesByScope(ctx, snap)
		warnBadRepoRecords(ctx, scan, bad)
		for key, item := range snap.Prefix(ctx, []byte(prefix)) {
			repo, ok := names[repoScope(strings.TrimPrefix(string(key), prefix))]
			if !ok {
				continue
			}
			if !yield(repo, item) {
				return
			}
		}
	}
}

// ListRepoConfigs returns the config of every repository that has one.
func (s *Store) ListRepoConfigs(ctx context.Context) ([]domain.MirrorRepoConfig, error) {
	var out []domain.MirrorRepoConfig
	for repo, item := range s.mirrorRecords(ctx, mirrorRepoPrefix, "mirror configs") {
		var pb storagepb.MirrorRepo
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return nil, fmt.Errorf("decode mirror config: %w", err)
		}
		out = append(out, decodeMirrorRepo(repo, &pb))
	}
	slices.SortFunc(out, func(a, b domain.MirrorRepoConfig) int { return strings.Compare(a.Repo.String(), b.Repo.String()) })
	return out, nil
}
func decodeMirrorStatus(repo domain.RepoName, pb *storagepb.MirrorState) domain.MirrorStatus {
	return domain.MirrorStatus{Repo: repo, State: domain.MirrorState(pb.State), Class: domain.MirrorFailureClass(pb.Class), Reason: pb.Reason, Detail: pb.Detail, ConsecutiveFailures: int(pb.ConsecutiveFailures), LastAttemptAt: decodeTime(pb.LastAttemptAt), LastSuccessAt: decodeTime(pb.LastSuccessAt), NextRetryAt: decodeTime(pb.NextRetryAt), PausedAt: decodeTime(pb.PausedAt), UpdatedAt: decodeTime(pb.UpdatedAt)}
}
func (s *Store) GetStatus(ctx context.Context, repo domain.RepoName) (domain.MirrorStatus, error) {
	var pb storagepb.MirrorState
	err := s.readMirrorRepo(ctx, mirrorStatePrefix, repo, &pb)
	return decodeMirrorStatus(repo, &pb), err
}
func (s *Store) PutStatus(ctx context.Context, c domain.MirrorStatus) error {
	// Detail is the tail of a remote's stderr, whose bytes are not ours: repair rather than lose
	// the status (which would stall the incident).
	c.Detail = strings.ToValidUTF8(c.Detail, "?")
	c.Reason = strings.ToValidUTF8(c.Reason, "?")
	return s.writeMirrorRepo(ctx, mirrorStatePrefix, c.Repo, &storagepb.MirrorState{State: string(c.State), Class: string(c.Class), Reason: c.Reason, Detail: c.Detail, ConsecutiveFailures: int32(c.ConsecutiveFailures), LastAttemptAt: encodeTime(c.LastAttemptAt), LastSuccessAt: encodeTime(c.LastSuccessAt), NextRetryAt: encodeTime(c.NextRetryAt), PausedAt: encodeTime(c.PausedAt), UpdatedAt: encodeTime(c.UpdatedAt)})
}
func (s *Store) ListStatus(ctx context.Context) ([]domain.MirrorStatus, error) {
	var out []domain.MirrorStatus
	for repo, item := range s.mirrorRecords(ctx, mirrorStatePrefix, "mirror statuses") {
		var pb storagepb.MirrorState
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return nil, fmt.Errorf("decode mirror state: %w", err)
		}
		out = append(out, decodeMirrorStatus(repo, &pb))
	}
	slices.SortFunc(out, func(a, b domain.MirrorStatus) int { return strings.Compare(a.Repo.String(), b.Repo.String()) })
	return out, nil
}
func (s *Store) GetSnapshot(ctx context.Context, repo domain.RepoName) (domain.MirrorSnapshot, error) {
	var pb storagepb.MirrorSnapshot
	err := s.readMirrorRepo(ctx, mirrorSnapshotPrefix, repo, &pb)
	out := domain.MirrorSnapshot{URL: pb.Url, AllBranches: pb.AllBranches, At: decodeTime(pb.At)}
	for _, ref := range pb.Refs {
		id, parseErr := domain.ParseObjectID(ref.Id)
		if parseErr != nil {
			return domain.MirrorSnapshot{}, fmt.Errorf("decode mirror snapshot ref: %w", parseErr)
		}
		out.Refs = append(out.Refs, domain.MirrorRef{Name: ref.Name, ID: id})
	}
	return out, err
}
func (s *Store) PutSnapshot(ctx context.Context, repo domain.RepoName, c domain.MirrorSnapshot) error {
	pb := &storagepb.MirrorSnapshot{Url: c.URL, AllBranches: c.AllBranches, At: encodeTime(c.At)}
	for _, ref := range c.Refs {
		pb.Refs = append(pb.Refs, &storagepb.MirrorSnapshotRef{Name: ref.Name, Id: ref.ID.String()})
	}
	return s.writeMirrorRepo(ctx, mirrorSnapshotPrefix, repo, pb)
}
func (s *Store) GetMirrorKey(ctx context.Context) ([]byte, time.Time, error) {
	var pb storagepb.MirrorKey
	err := s.readMirrorGlobal(ctx, domain.MirrorKeyPath, &pb)
	return pb.Sealed, decodeTime(pb.CreatedAt), err
}
func (s *Store) PutMirrorKey(ctx context.Context, sealed []byte, at time.Time, ifAbsent bool) error {
	var b kv.Batch
	key := []byte(domain.MirrorKeyPath)
	if ifAbsent {
		b.RequireAbsent(key)
	}
	b.Put(key, mustMarshal(&storagepb.MirrorKey{Sealed: sealed, CreatedAt: encodeTime(at)})) // bytes and a timestamp: always encodable
	_, err := s.db.Apply(ctx, &b)
	if ifAbsent && errors.Is(err, kv.ErrConflict) {
		return domain.ErrAlreadyExists
	}
	if err != nil {
		return fmt.Errorf("store mirror key: %w", err)
	}
	return nil
}
