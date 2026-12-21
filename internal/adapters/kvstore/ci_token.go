// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the job repository tokens and of the action resolutions,
// written by CI.Apply under the lock of their run:
//
//	ghtoken/<id>                                        CIRepoToken
//	ghtokenhash/<hash>                                  token id
//	ghtokenjob/<run:020d>/<attempt:010d>/<job>/<id>     the id: the tokens of a job
//	ghtokenrepo/<scope>/<id>                            the id: the tokens that read a repository
//	actres/<run:020d>/<attempt:010d>/<sha256(key)>      CIActionResolution
//
// <scope> is that of the repository the token reads (repoScope), from the
// repository ID the token is bound to (CIRepoToken.repo_id).
// Stored tokens use token/ and tokenhash/: the two families never meet, so a
// job token is never listed, revoked or managed as a stored token.
const (
	repoTokenPrefix     = "ghtoken/"
	repoTokenHashPrefix = "ghtokenhash/"
	repoTokenJobPrefix  = "ghtokenjob/"
	repoTokenRepoPrefix = "ghtokenrepo/"
	resolutionPrefix    = "actres/"
)

var _ ports.CIRepoTokenStore = (*CI)(nil)

func repoTokenKey(id string) []byte { return []byte(repoTokenPrefix + id) }
func repoTokenHashKey(h domain.TokenHash) []byte {
	return []byte(repoTokenHashPrefix + h.String())
}
func repoTokenJobPrefixOf(runID int64, attempt int32, jobID string) string {
	return fmt.Sprintf("%s%020d/%010d/%s/", repoTokenJobPrefix, runID, attempt, jobID)
}
func repoTokenJobKey(t domain.CIRepoToken) []byte {
	return []byte(repoTokenJobPrefixOf(t.RunID, t.RunAttempt, t.JobID) + t.ID)
}
func repoTokenRepoPrefixOf(sc repoScope) string { return sc.prefix(repoTokenRepoPrefix) }
func repoTokenRepoKey(sc repoScope, id string) []byte {
	return []byte(repoTokenRepoPrefixOf(sc) + id)
}

// repoTokenRepoKeyOf is the entry of the token in the list of the repository
// it reads, or nil for a token bound to no repository ID (none since schema
// 16; liveCIRepoToken refuses such a token).
func repoTokenRepoKeyOf(t domain.CIRepoToken) []byte {
	if t.RepoID == "" {
		return nil
	}
	return repoTokenRepoKey(scopeOf(t.RepoID), t.ID)
}
func resolutionKey(runID int64, attempt int32, key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return []byte(fmt.Sprintf("%s%020d/%010d/%s", resolutionPrefix, runID, attempt, hex.EncodeToString(sum[:])))
}

func encodeRepoToken(t domain.CIRepoToken) []byte {
	return mustMarshal(&storagepb.CIRepoToken{
		Id: t.ID, Hash: t.Hash[:], Repo: t.Repo.String(), RepoId: string(t.RepoID), RunId: t.RunID, RunAttempt: t.RunAttempt, JobId: t.JobID,
		Archive: t.Archive, ExpiresAt: encodeTime(t.ExpiresAt), CreatedAt: encodeTime(t.CreatedAt), Sha: t.Sha, Permissions: t.Permissions, Oidc: t.OIDC,
	})
}

func decodeRepoToken(val []byte) (domain.CIRepoToken, error) {
	var pb storagepb.CIRepoToken
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.CIRepoToken{}, fmt.Errorf("decode repo token: %w", err)
	}
	repo, err := domain.ParseRepoName(pb.GetRepo())
	if err != nil {
		return domain.CIRepoToken{}, fmt.Errorf("decode repo token: %w", err)
	}
	t := domain.CIRepoToken{
		ID: pb.GetId(), Repo: repo, RepoID: domain.RepoID(pb.GetRepoId()), RunID: pb.GetRunId(), RunAttempt: pb.GetRunAttempt(), JobID: pb.GetJobId(),
		Archive: pb.GetArchive(), ExpiresAt: decodeTime(pb.GetExpiresAt()), CreatedAt: decodeTime(pb.GetCreatedAt()),
		Sha: pb.GetSha(), Permissions: pb.GetPermissions(), OIDC: pb.GetOidc(),
	}
	copy(t.Hash[:], pb.GetHash())
	return t, nil
}

// afterRepoTokenSnapshot is a test hook: it runs after stageRepoTokens took
// its snapshot. Nil outside tests.
var afterRepoTokenSnapshot func()

// stageRepoTokens stages the creation of the tokens, the deletion of the
// tokens of the jobs to revoke, and the resolutions to keep.
//
// A new token is bound to the ID it carries, or to the repository of the
// write (CIWrite.RepoID) when it carries none, and is written under the scope
// of that ID, read here by ID (scopes): its name does not matter. The
// batch guards the repository on that record like the other CI records
// (guarded, then repoScopes.guard), so a concurrent metadata write (activity,
// settings) fails the batch; Apply stages it again while the repository keeps
// its ID, so it does not fail the flush. A token whose ID no longer matches
// the current repository is also refused when read (liveCIRepoToken).
func (c *CI) stageRepoTokens(ctx context.Context, b *kv.Batch, scopes *repoScopes, w ports.CIWrite, guarded map[domain.RepoID]bool) error {
	snap := c.db.Snapshot(ctx)
	if afterRepoTokenSnapshot != nil {
		afterRepoTokenSnapshot()
	}
	for _, ref := range w.RevokeJobs {
		for key, item := range snap.Prefix(ctx, []byte(repoTokenJobPrefixOf(ref.RunID, ref.RunAttempt, ref.JobID))) {
			b.Delete(append([]byte(nil), key...))
			id := string(item.Value)
			if id == "" {
				id = string(key[strings.LastIndexByte(string(key), '/')+1:])
			}
			b.Delete(repoTokenKey(id))
			if it, ok := snap.Get(ctx, repoTokenKey(id)); ok {
				if t, err := decodeRepoToken(it.Value); err == nil {
					b.Delete(repoTokenHashKey(t.Hash))
					if k := repoTokenRepoKeyOf(t); k != nil {
						b.Delete(k)
					}
				}
			}
		}
	}
	for _, t := range w.RepoTokens {
		// A token bound to no ID is the job's own: of the repository of the
		// write. One bound to an ID (the archive of another repository) is
		// of that repository, whatever name it carries.
		if t.RepoID == "" {
			t.RepoID = w.RepoID
		}
		if _, err := scopes.scope(ctx, t.RepoID); err != nil {
			if errors.Is(err, domain.ErrNotFound) && t.RepoID != w.RepoID && replacedUnder(ctx, c.db, t.Repo, t.RepoID) {
				return domain.ErrConflict // the token's repository was replaced under its name
			}
			return err
		}
		b.RequireAbsent(repoTokenKey(t.ID))
		b.RequireAbsent(repoTokenHashKey(t.Hash))
		b.Put(repoTokenKey(t.ID), encodeRepoToken(t))
		b.Put(repoTokenHashKey(t.Hash), []byte(t.ID))
		b.Put(repoTokenJobKey(t), []byte(t.ID))
		b.Put(repoTokenRepoKeyOf(t), []byte(t.ID))
		guarded[t.RepoID] = true
	}
	if err := c.guardResolutionRuns(ctx, b, scopes, w); err != nil {
		return err
	}
	for _, r := range w.Resolutions {
		b.Put(resolutionKey(r.RunID, r.RunAttempt, r.Key), mustMarshal(&storagepb.CIActionResolution{
			Key: r.Key, NameWithOwner: r.NameWithOwner, ResolvedSha: r.ResolvedSHA, Source: int32(r.Source), //nolint:gosec // 1 or 2
			RepoId: string(r.RepoID),
		}))
	}
	return nil
}

// guardResolutionRuns makes the batch require the run of each resolution, as
// read now under the scope of its repository (repoScopes, which also fences
// it): the run named by its source record (runsrc/), at the version read. The
// resolution keys are named by the run ID only, so without it a batch of
// resolutions alone would put them back for a run that Delete or Sweep
// removed, or under a repository being deleted, where no later chunk lists
// them. A run gone, or a repository gone or fenced, is domain.ErrNotFound. A
// run the batch writes itself is already required at its version (stage).
func (c *CI) guardResolutionRuns(ctx context.Context, b *kv.Batch, scopes *repoScopes, w ports.CIWrite) error {
	done := map[int64]bool{}
	for _, r := range w.Runs {
		done[r.ID] = true
	}
	for _, r := range w.Resolutions {
		if done[r.RunID] {
			continue
		}
		done[r.RunID] = true
		src, err := c.GetRunSource(ctx, r.RunID)
		if err != nil {
			return err
		}
		// The run of a resolution is of the repository of the write.
		if src.RepoID != w.RepoID {
			return fmt.Errorf("resolution of run %d: %w: of another repository than the write", r.RunID, domain.ErrNotFound)
		}
		sc, err := scopes.scope(ctx, src.RepoID)
		if err != nil {
			return err
		}
		item, ok := c.db.Get(ctx, runKey(sc, r.RunID))
		if !ok {
			return domain.ErrNotFound
		}
		b.RequireVersion(runKey(sc, r.RunID), item.Version)
	}
	return nil
}

// FindRepoTokenByHash resolves the hash index, then reads the token.
func (c *CI) FindRepoTokenByHash(ctx context.Context, hash domain.TokenHash) (domain.CIRepoToken, error) {
	snap := c.db.Snapshot(ctx)
	idx, ok := snap.Get(ctx, repoTokenHashKey(hash))
	if !ok {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	it, ok := snap.Get(ctx, repoTokenKey(string(idx.Value)))
	if !ok {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	t, err := decodeRepoToken(it.Value)
	if err != nil {
		return domain.CIRepoToken{}, err
	}
	if t.Hash != hash || !liveCIRepoToken(ctx, snap, &t) {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	return t, nil
}

// GetRepoToken reads ghtoken/<id>.
func (c *CI) GetRepoToken(ctx context.Context, id string) (domain.CIRepoToken, error) {
	if !validTokenID(id) {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	snap := c.db.Snapshot(ctx)
	it, ok := snap.Get(ctx, repoTokenKey(id))
	if !ok {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	t, err := decodeRepoToken(it.Value)
	if err == nil && !liveCIRepoToken(ctx, snap, &t) {
		return domain.CIRepoToken{}, domain.ErrNotFound
	}
	return t, err
}

// GetActionResolution reads the resolution kept for the key.
func (c *CI) GetActionResolution(ctx context.Context, runID int64, attempt int32, key string) (domain.CIActionResolution, error) {
	it, ok := c.db.Get(ctx, resolutionKey(runID, attempt, key))
	if !ok {
		return domain.CIActionResolution{}, domain.ErrNotFound
	}
	var pb storagepb.CIActionResolution
	if err := proto.Unmarshal(it.Value, &pb); err != nil {
		return domain.CIActionResolution{}, fmt.Errorf("decode action resolution: %w", err)
	}
	return domain.CIActionResolution{
		RunID: runID, RunAttempt: attempt, Key: pb.GetKey(), NameWithOwner: pb.GetNameWithOwner(),
		ResolvedSHA: pb.GetResolvedSha(), Source: domain.CIActionSource(pb.GetSource()), RepoID: domain.RepoID(pb.GetRepoId()),
	}, nil
}

// tokenKeys lists the keys of the token with that id, found through via: its
// entry in the list of its job or of its repository, or nil. The record leads
// to its hash index and to both entries, so it comes after them; via led to
// the record, so it comes last and is left to the caller. A delete in chunks
// stopped anywhere in that order keeps a key that lists the rest again: via,
// found by its prefix, or the record.
func tokenKeys(ctx context.Context, snap *kv.Snapshot, id string, via []byte) [][]byte {
	record := repoTokenKey(id)
	it, ok := snap.Get(ctx, record)
	if !ok {
		return [][]byte{record}
	}
	t, err := decodeRepoToken(it.Value)
	if err != nil {
		return [][]byte{record}
	}
	keys := [][]byte{repoTokenHashKey(t.Hash)}
	for _, k := range [][]byte{repoTokenJobKey(t), repoTokenRepoKeyOf(t)} {
		if k != nil && !bytes.Equal(k, via) {
			keys = append(keys, k)
		}
	}
	return append(keys, record)
}

// repoTokenKeys lists the keys of the repository tokens and action
// resolutions of a run, for its deletion.
func repoTokenKeys(ctx context.Context, snap *kv.Snapshot, runID int64) [][]byte {
	var keys [][]byte
	for key, item := range snap.Prefix(ctx, []byte(fmt.Sprintf("%s%020d/", repoTokenJobPrefix, runID))) {
		entry := slices.Clone(key)
		keys = append(keys, tokenKeys(ctx, snap, string(item.Value), entry)...)
		keys = append(keys, entry)
	}
	for key := range snap.Prefix(ctx, []byte(fmt.Sprintf("%s%020d/", resolutionPrefix, runID))) {
		keys = append(keys, append([]byte(nil), key...))
	}
	return keys
}

// repoTokenGlobals are the prefixes of the keys of a repository token.
var repoTokenGlobals = []string{repoTokenPrefix, repoTokenHashPrefix, repoTokenJobPrefix}

// repoTokenDependents lists the keys of the token that a ghtokenrepo/ entry
// names, for Delete (repoDataFamilies): every repository token that reads the
// repository, whichever job holds it, so the archive tokens given to the jobs
// of other repositories go with the repository they read. The entry itself is
// left to the family, which lists it last.
func repoTokenDependents(ctx context.Context, snap *kv.Snapshot, key []byte, item kv.Item) [][]byte {
	return tokenKeys(ctx, snap, string(item.Value), key)
}

// CountRepoTokens counts the job repository tokens that read the repository
// (every job's, archive tokens included). It serves tests and diagnostics.
func (c *CI) CountRepoTokens(ctx context.Context, repo domain.RepoName) (int, error) {
	snap := c.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if !found {
		return 0, err
	}
	n := 0
	for range snap.Prefix(ctx, []byte(repoTokenRepoPrefixOf(sc))) {
		n++
	}
	return n, nil
}

// liveCIRepoToken tells whether the repository the token is bound to
// (token.RepoID) still exists in snap, and names it in token by its current
// name: the name stored with the token is that of when the token was given,
// which a rename does not rewrite. The name is read from the ID reservation
// (nameOfScope), and the repository record of that name must have the ID: a
// token is a credential, so the two indexes must agree. A token bound to no
// ID is not live.
func liveCIRepoToken(ctx context.Context, snap *kv.Snapshot, token *domain.CIRepoToken) bool {
	name, err := newScopeNames(snap).of(ctx, token.RepoID)
	if err != nil {
		return false
	}
	item, ok := snap.Get(ctx, repoKey(name))
	if !ok {
		return false
	}
	if _, id, err := decodeRepoNameID(item.Value); err != nil || id != token.RepoID {
		return false
	}
	token.Repo = name
	return true
}

// upgradeCIRepoTokenLimits binds each job repository token to the ID of the
// repository it names. A token whose repository is missing, or older than the
// token (created again under the name since), is deleted with its indexes
// instead: it belonged to a repository that no longer exists. Bound tokens
// are skipped, so it resumes after a crash.
func upgradeCIRepoTokenLimits(ctx context.Context, c *upgradeChunks, snap *kv.Snapshot, repos map[string]*storagepb.Repo) error {
	for key, item := range snap.Prefix(ctx, []byte(repoTokenPrefix)) {
		var pb storagepb.CIRepoToken
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return fmt.Errorf("decode %s: %w", key, err)
		}
		if pb.GetRepoId() != "" {
			continue
		}
		repo := repos[pb.GetRepo()]
		if repo.GetId() != "" && !decodeTime(pb.GetCreatedAt()).Before(decodeTime(repo.GetCreatedAt())) {
			pb.RepoId = repo.GetId()
			c.put(key, item.Version, mustMarshal(&pb))
		} else {
			c.require(key, item.Version)
			for _, k := range tokenKeys(ctx, snap, pb.GetId(), nil) {
				c.delete(k)
			}
			// Schema 16 runs before the re-key: the entry of the token in
			// the list of its repository is still under the name.
			c.delete([]byte(repoTokenRepoPrefix + pb.GetRepo() + "/" + pb.GetId()))
		}
		if err := c.next(ctx); err != nil {
			return err
		}
	}
	return nil
}
