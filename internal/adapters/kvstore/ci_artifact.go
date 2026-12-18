// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the CI artifacts (CI-4 D3). New prefixes only: an older build
// ignores them, so there is no schema change.
//
//	artifact/<scope>/<run:020d>/<id:020d>  CIArtifact
//	artifactid/<id:020d>                   index: "<scope>/<run:020d>"
//	artifactblk/<id:020d>/<hex(block id)>  CIArtifactBlock: a staged block
//	artifactuse/<scope>                    CIArtifactUsage: bytes charged
//	artifactseq                            Sequence: last artifact id
//
// <scope> is that of the repository (repoScope), in the id index too: a
// rename rewrites none of these keys.
// Every write of the artifacts of a repository requires and rewrites its
// usage record (ports.CIArtifactWrite). The records of a repository go with it
// (repoDataFamilies); those of a run that retention removed are deleted by the sweep of
// the artifacts, which refunds them.
const (
	artifactPrefix    = "artifact/"
	artifactIDPrefix  = "artifactid/"
	artifactBlkPrefix = "artifactblk/"
	artifactUsePrefix = "artifactuse/"
	artifactSeqKey    = "artifactseq"
)

func artifactRunPrefix(sc repoScope, runID int64) string {
	return sc.prefix(artifactPrefix) + fmt.Sprintf(idFormat, runID) + "/"
}
func artifactKey(sc repoScope, runID, id int64) []byte {
	return []byte(artifactRunPrefix(sc, runID) + fmt.Sprintf(idFormat, id))
}
func artifactIDKey(id int64) []byte { return []byte(artifactIDPrefix + fmt.Sprintf(idFormat, id)) }
func artifactBlocksPrefix(id int64) string {
	return artifactBlkPrefix + fmt.Sprintf(idFormat, id) + "/"
}
func artifactBlockKey(id int64, block []byte) []byte {
	return []byte(artifactBlocksPrefix(id) + hex.EncodeToString(block))
}
func artifactUseKey(sc repoScope) []byte { return sc.key(artifactUsePrefix) }

// CIArtifacts is the ermite-kv backed ports.CIArtifactStore. It shares the
// database of the Store it comes from.
type CIArtifacts struct {
	db *kv.DB
}

var _ ports.CIArtifactStore = (*CIArtifacts)(nil)

// Artifacts returns the artifact store over the same database. It is valid
// until the Store is closed.
func (s *Store) Artifacts() *CIArtifacts { return &CIArtifacts{db: s.db} }

// --- encoding ---

var artifactStates = []struct {
	d domain.CIArtifactState
	p storagepb.CIArtifactState
}{
	{domain.CIArtifactPending, storagepb.CIArtifactState_CI_ARTIFACT_STATE_PENDING},
	{domain.CIArtifactCommitted, storagepb.CIArtifactState_CI_ARTIFACT_STATE_COMMITTED},
	{domain.CIArtifactFinal, storagepb.CIArtifactState_CI_ARTIFACT_STATE_FINAL},
}

// encodeArtifact serializes an artifact for storage.
//
//hexcheck:ignore suspicious-business-logic-in-adapter validates artifact storage identifiers, UTF-8 and enum encoding before protobuf serialization
func encodeArtifact(a domain.CIArtifact) ([]byte, error) {
	if a.Repo.IsZero() || a.ID < 1 || a.RunID < 1 {
		return nil, fmt.Errorf("%w: artifact without id, run or repository", domain.ErrInvalid)
	}
	if !utf8.ValidString(a.Name) || !utf8.ValidString(a.MediaType) || !utf8.ValidString(a.JobID) {
		return nil, fmt.Errorf("%w: artifact strings must be valid UTF-8", domain.ErrInvalid)
	}
	pb := &storagepb.CIArtifact{
		Id: a.ID, Repo: a.Repo.String(), RunId: a.RunID, Attempt: a.Attempt, JobId: a.JobID,
		Name: a.Name, MediaType: a.MediaType, Size: a.Size, Digest: a.Digest,
		CreatedAt: encodeTime(a.CreatedAt), ExpiresAt: encodeTime(a.ExpiresAt),
		Charged: a.Charged, ListDigest: a.ListDigest, Store: string(a.Store),
	}
	if a.Assignment != (domain.TokenHash{}) {
		pb.Assignment = a.Assignment[:]
	}
	for _, s := range artifactStates {
		if s.d == a.State {
			pb.State = s.p
		}
	}
	if pb.State == storagepb.CIArtifactState_CI_ARTIFACT_STATE_UNSPECIFIED {
		return nil, fmt.Errorf("%w: artifact state %q", domain.ErrInvalid, a.State)
	}
	return mustMarshal(pb), nil
}

// decodeArtifact reads an artifact stored under the scope of the repository
// of ID id, named repo.
func decodeArtifact(item kv.Item, repo domain.RepoName, id domain.RepoID) (domain.CIArtifact, error) {
	var pb storagepb.CIArtifact
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.CIArtifact{}, fmt.Errorf("decode artifact: %w", err)
	}
	a := domain.CIArtifact{
		ID: pb.GetId(), Repo: repo, RepoID: id, RunID: pb.GetRunId(), Attempt: pb.GetAttempt(), JobID: pb.GetJobId(),
		Name: pb.GetName(), MediaType: pb.GetMediaType(), Size: pb.GetSize(), Digest: pb.GetDigest(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), ExpiresAt: decodeTime(pb.GetExpiresAt()),
		Charged: pb.GetCharged(), ListDigest: pb.GetListDigest(), Version: item.Version,
		Store: domain.CIArtifactStore(pb.GetStore()),
	}
	copy(a.Assignment[:], pb.GetAssignment())
	for _, s := range artifactStates {
		if s.p == pb.GetState() {
			a.State = s.d
		}
	}
	if a.State == "" {
		return domain.CIArtifact{}, fmt.Errorf("decode artifact %d: unknown state %v", a.ID, pb.GetState())
	}
	return a, nil
}

// --- reads ---

// artifactIDTries bounds the attempts of NextArtifactID: each conflict means
// another call took an id, and uploads begin many at once.
const artifactIDTries = 1000

// NextArtifactID takes the next id in its own batch.
func (c *CIArtifacts) NextArtifactID(ctx context.Context) (int64, error) {
	ci := &CI{db: c.db}
	for range artifactIDTries {
		last, item, ok, err := ci.readSeq(ctx, []byte(artifactSeqKey))
		if err != nil {
			return 0, err
		}
		var b kv.Batch
		stageSeq(&b, []byte(artifactSeqKey), item, ok, last+1)
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("take an artifact id: %w", err)
		}
		return last + 1, nil
	}
	return 0, fmt.Errorf("take an artifact id: %w", domain.ErrConflict)
}

// ArtifactUsage reads artifactuse/<scope>; a repository that does not exist
// has used nothing.
func (c *CIArtifacts) ArtifactUsage(ctx context.Context, repo domain.RepoName) (int64, uint64, error) {
	snap := c.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return 0, 0, err
	}
	item, ok := snap.Get(ctx, artifactUseKey(sc))
	if !ok {
		return 0, 0, nil
	}
	var pb storagepb.CIArtifactUsage
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return 0, 0, fmt.Errorf("decode artifact usage: %w", err)
	}
	return pb.GetUsed(), item.Version, nil
}

// GetArtifact resolves the id index, then reads the record under the scope
// the index names. An artifact of a repository that no longer exists (its ID
// reservation is gone), or whose index names no scope, is domain.ErrNotFound.
func (c *CIArtifacts) GetArtifact(ctx context.Context, id int64) (domain.CIArtifact, error) {
	snap := c.db.Snapshot(ctx)
	idx, ok := snap.Get(ctx, artifactIDKey(id))
	if !ok || id < 1 {
		return domain.CIArtifact{}, domain.ErrNotFound
	}
	sc, runID, err := decodeArtifactIndex(idx.Value)
	if err != nil {
		return domain.CIArtifact{}, err
	}
	name, err := nameOfScope(ctx, snap, sc)
	if err != nil {
		return domain.CIArtifact{}, err
	}
	item, ok := snap.Get(ctx, artifactKey(sc, runID, id))
	if !ok {
		return domain.CIArtifact{}, domain.ErrNotFound
	}
	return decodeArtifact(item, name, sc.id())
}

// encodeArtifactIndex is the value of the id index of an artifact of run
// runID, under the scope sc of its repository.
func encodeArtifactIndex(sc repoScope, runID int64) []byte {
	return []byte(string(sc) + "/" + fmt.Sprintf(idFormat, runID))
}

// decodeArtifactIndex reads the id index of an artifact. An index that names
// no scope (one written under a name by a build before the re-key, whose
// artifact has no repository left) is domain.ErrNotFound.
func decodeArtifactIndex(val []byte) (repoScope, int64, error) {
	seg, run, ok := strings.Cut(string(val), "/")
	if !ok {
		return "", 0, fmt.Errorf("decode artifact index %q", val)
	}
	sc, ok := parseScope(seg)
	if !ok {
		return "", 0, domain.ErrNotFound
	}
	runID, err := strconv.ParseInt(run, 10, 64)
	if err != nil {
		return "", 0, fmt.Errorf("decode artifact index: %w", err)
	}
	return sc, runID, nil
}

// RunArtifacts lists artifact/<scope>/<run>/, which is in id order.
func (c *CIArtifacts) RunArtifacts(ctx context.Context, repo domain.RepoName, runID int64) ([]domain.CIArtifact, error) {
	snap := c.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return nil, err
	}
	return c.list(ctx, snap, artifactRunPrefix(sc, runID), repo, sc.id())
}

// AllArtifacts lists artifacts of live repositories, naming each by its scope.
func (c *CIArtifacts) AllArtifacts(ctx context.Context) ([]domain.CIArtifact, error) {
	return c.list(ctx, c.db.Snapshot(ctx), artifactPrefix, domain.RepoName{}, "")
}

// list decodes the artifacts under prefix: those of the repository repo of ID
// id, or, when repo is zero, of every live repository, named by their scope.
func (c *CIArtifacts) list(ctx context.Context, snap *kv.Snapshot, prefix string, repo domain.RepoName, id domain.RepoID) ([]domain.CIArtifact, error) {
	names := newScopeNames(snap)
	var out []domain.CIArtifact
	for key, item := range snap.Prefix(ctx, []byte(prefix)) {
		name, repoID := repo, id
		if name.IsZero() {
			sc, _, ok := cutScope(key, artifactPrefix)
			if !ok {
				return nil, fmt.Errorf("artifact key %q", key)
			}
			if _, ok := parseScope(string(sc)); !ok {
				continue // a legacy key not bound to a repository
			}
			var err error
			repoID = sc.id()
			name, err = names.of(ctx, repoID)
			if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalid) {
				continue // the repository is gone, or its reservation names none
			}
			if err != nil {
				return nil, err
			}
		}
		a, err := decodeArtifact(item, name, repoID)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, a)
	}
	return out, nil
}

// ArtifactBlocks lists artifactblk/<id>/.
func (c *CIArtifacts) ArtifactBlocks(ctx context.Context, id int64) ([]ports.CIArtifactBlock, error) {
	prefix := artifactBlocksPrefix(id)
	var out []ports.CIArtifactBlock
	for key, item := range c.db.Snapshot(ctx).Prefix(ctx, []byte(prefix)) {
		block, err := hex.DecodeString(strings.TrimPrefix(string(key), prefix))
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		var pb storagepb.CIArtifactBlock
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, ports.CIArtifactBlock{ArtifactID: id, ID: block, Size: pb.GetSize(), File: pb.GetFile()})
	}
	return out, nil
}

// BlockArtifactIDs lists the artifact ids under artifactblk/.
func (c *CIArtifacts) BlockArtifactIDs(ctx context.Context) ([]int64, error) {
	var ids []int64
	for key := range c.db.Snapshot(ctx).Prefix(ctx, []byte(artifactBlkPrefix)) {
		raw, _, _ := strings.Cut(strings.TrimPrefix(string(key), artifactBlkPrefix), "/")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		if len(ids) == 0 || ids[len(ids)-1] != id {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// --- writes ---

// ApplyArtifacts writes w in one batch, under the scope of w.Repo, which must
// be the repository of ID w.RepoID: a repository that does not exist, or that
// the name no longer names (deleted and created again), is domain.ErrNotFound.
// Each call is one attempt and checks the ID again; the batch then lands under
// that scope only, and fails if the repository is deleted before it commits:
// the usage record it requires at its version, or the repository record it
// guards when the usage record or an artifact is new, goes with the
// repository.
func (c *CIArtifacts) ApplyArtifacts(ctx context.Context, w ports.CIArtifactWrite) error {
	var b kv.Batch
	scopes := newRepoScopes(c.db)
	sc, err := scopes.scope(ctx, w.Repo)
	if err != nil {
		return err
	}
	if w.RepoID == "" || sc.id() != w.RepoID {
		return domain.ErrNotFound // another repository took the name
	}
	guard := false
	if w.UsageVersion == 0 {
		b.RequireAbsent(artifactUseKey(sc))
		guard = true
	} else {
		b.RequireVersion(artifactUseKey(sc), w.UsageVersion)
	}
	b.Put(artifactUseKey(sc), mustMarshal(&storagepb.CIArtifactUsage{Used: w.Used}))
	snap := c.db.Snapshot(ctx)
	for _, a := range w.Put {
		if a.Repo != w.Repo || (a.RepoID != "" && a.RepoID != w.RepoID) {
			return fmt.Errorf("%w: artifact %d of another repository", domain.ErrInvalid, a.ID)
		}
		val, err := encodeArtifact(a)
		if err != nil {
			return err
		}
		stage(&b, artifactKey(sc, a.RunID, a.ID), val, a.Version)
		if a.Version == 0 {
			b.RequireAbsent(artifactIDKey(a.ID))
			b.Put(artifactIDKey(a.ID), encodeArtifactIndex(sc, a.RunID))
			guard = true
		}
	}
	for _, a := range w.Delete {
		if a.Repo != w.Repo || (a.RepoID != "" && a.RepoID != w.RepoID) || a.Version == 0 {
			return fmt.Errorf("%w: delete of artifact %d", domain.ErrInvalid, a.ID)
		}
		key := artifactKey(sc, a.RunID, a.ID)
		b.RequireVersion(key, a.Version)
		b.Delete(key)
		b.Delete(artifactIDKey(a.ID))
		for k := range snap.Prefix(ctx, []byte(artifactBlocksPrefix(a.ID))) {
			b.Delete(slices.Clone(k))
		}
	}
	for _, id := range w.DropBlocks {
		for k := range snap.Prefix(ctx, []byte(artifactBlocksPrefix(id))) {
			b.Delete(slices.Clone(k))
		}
	}
	for _, blk := range w.PutBlocks {
		if !utf8.ValidString(blk.File) {
			return fmt.Errorf("%w: block file name", domain.ErrInvalid)
		}
		b.Put(artifactBlockKey(blk.ArtifactID, blk.ID), mustMarshal(&storagepb.CIArtifactBlock{Size: blk.Size, File: blk.File}))
	}
	if guard {
		if err := scopes.guard(ctx, &b, w.Repo); err != nil {
			return err
		}
	}
	scopes.fence(&b)
	_, err = c.db.Apply(ctx, &b)
	if errors.Is(err, kv.ErrConflict) {
		if scopes.fenced(ctx) {
			return domain.ErrNotFound // being deleted
		}
		return domain.ErrConflict
	}
	if err != nil {
		return fmt.Errorf("write the artifacts of %q: %w", w.Repo, err)
	}
	return nil
}

// artifactDependents lists the id index and the blocks of an artifact record,
// for Delete (repoDataFamilies).
func artifactDependents(ctx context.Context, snap *kv.Snapshot, _ []byte, item kv.Item) [][]byte {
	a, err := decodeArtifact(item, domain.RepoName{}, "")
	if err != nil {
		return nil
	}
	keys := [][]byte{artifactIDKey(a.ID)}
	for k := range snap.Prefix(ctx, []byte(artifactBlocksPrefix(a.ID))) {
		keys = append(keys, slices.Clone(k))
	}
	return keys
}

// DeleteBlocks removes artifactblk/<id>/.
func (c *CIArtifacts) DeleteBlocks(ctx context.Context, id int64) error {
	var b kv.Batch
	for k := range c.db.Snapshot(ctx).Prefix(ctx, []byte(artifactBlocksPrefix(id))) {
		b.Delete(slices.Clone(k))
	}
	if b.Len() == 0 {
		return nil
	}
	if _, err := c.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("delete the blocks of artifact %d: %w", id, err)
	}
	return nil
}
