// SPDX-License-Identifier: AGPL-3.0-or-later

// Package kvstore implements the metadata ports over ermite-kv. Values are
// the protobuf messages of proto/ermite/storage.
package kvstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// SchemaVersion is the storage schema this build reads and writes. Version 2
// adds branch prefixes to tokens: a build that does not know them would treat
// a branch-limited token as unrestricted, so it must refuse the data
// (ErrSchemaTooNew) instead. Version 3 adds the records of CI-3 that an older
// build would misread: the call and scoped jobs of reusable workflows (it would
// run the jobs of a called workflow as jobs of the caller's file, and plan the
// call itself), the head commit of the runs of merge requests
// (CIRun.head_sha: it would attach their checks to the merge commit, where
// nothing looks for them), and the index of the open merge requests by source
// branch (mropen/: an older build would not keep it up to date; the upgrade
// builds it once, see BuildOpenIndex). Version 4 adds the issues (is/, isc/,
// isopen/, numbered from the same mrseq/ sequence as the merge requests, and
// RepoSettings.issues): an older build would not delete them with their
// repository, nor keep the numbers apart, and it would misread the issue:write
// scope, so it must refuse the data. It also adds the pending issues of the
// public form (ispend/<repo>/<id>, removed with their repository), the bans of
// their submitters (isban/<hex hash>) and the form's server key
// (meta/issuekey). The upgrade also adds mr:review and issue:write (each only
// if missing) to the stored tokens that held all nine original scopes with no
// repository list and no branch prefix, so that they keep the owner rights (see
// upgradeTokens). Version 5 grants mr:force-merge to unrestricted tokens
// holding all eleven previous scopes, preserving their owner rights. Version 6
// adds releases and release:write; older builds cannot clean up their metadata
// or preserve the owner rights of upgraded tokens (see upgradeReleaseTokens).
// Version 7 adds the latest-release index; older writers would leave it stale.
// Version 8 adds resolved issues and history (isev/, mrev/), and rewrites
// merge-closed issues as resolved; older builds cannot decode state 4.
// Version 9 adds archived repositories (an older build would accept writes to
// them) and the Bernard records dpend/ (snooze, job and merge request state
// included) and dign/ (an older build would not remove them with their
// repository), plus the global dseen/.
// Version 10 adds journal:read: unrestricted tokens holding all thirteen
// previous scopes get it, so they keep the owner rights (see
// upgradeJournalTokens); an older build would drop the unknown scope and
// strip those rights again.
// Version 11 moves Bernard's jobs onto CI runs: RepoDeps.run_id and run_updates
// replace job_id, and a CIJob may carry deps (an older build would plan it as a
// workflow job and misread the records). The upgrade fails the applying records
// and shortens the failed ones, see upgradeDepsRecords.
// Version 12 moves Bernard application state into independent batches. The upgrade
// preserves the legacy base batch and fails interrupted dependency runs.
// Version 13 groups the major batches by family (domain.FamilyBatchKey), see
// upgradeDepsFamilies.
// Version 14 adds release:draft: unrestricted tokens holding all fourteen
// previous scopes get it, so they keep the owner rights (see
// upgradeReleaseDraftTokens), and marks every existing release as
// ever published (see upgradeReleasesEverPublished).
// Version 15 assigns an immutable ID to each repository (schemaRepoIDs).
// Version 16 binds repository token restrictions to repository IDs
// (schemaTokenRepoIDs).
// Versions 17 and 18 move the per-repository keys from names to IDs
// (schemaRekeyStarted, schemaRekeyed, see rekeyRepos): an older build would
// look for them under the name and find nothing.
// Versions 19 and 20 move the Git directories from repos/<name>.git to
// repos/@<id>.git (schemaDirsPending, schemaDirsMoved, see FinishRepoDirs): an
// older build would look for them under the name and find nothing.
const SchemaVersion = schemaDirsMoved

const (
	// schemaRepoIDs is the schema that assigns repository IDs, see upgradeRepoIDs.
	schemaRepoIDs = 15
	// schemaTokenRepoIDs is the schema that binds token limits to repository
	// IDs, see upgradeTokenRepoLimits.
	schemaTokenRepoIDs = 16
)

const schemaKey = "meta/schema"

// kvOptions are the ermite-kv options of Open; tests lower MaxBatchBytes.
var kvOptions kv.Options

// upgradeChunkBytes bounds the estimated encoded size of each chunk of a
// per-record upgrade (upgradeChunks), far below ermite-kv's MaxBatchBytes
// (16 MiB by default).
var upgradeChunkBytes = 1 << 20

// ErrSchemaTooNew means the data was written by a newer ermite.
var ErrSchemaTooNew = errors.New("storage schema is newer than this ermite supports")

// Store is the ermite-kv backed metadata store.
type Store struct {
	db    *kv.DB
	locks *numberLocks // shared by the merge request and issue stores
}

var _ ports.RepoMetaStore = (*Store)(nil)

// Open opens (or creates) the database in dir and checks the storage schema:
// a lower version is upgraded up to schemaDirsPending, where the caller moves
// the Git directories (RepoDirsPending, FinishRepoDirs), a higher one stops
// with ErrSchemaTooNew. A store without a schema key is initialized: at
// SchemaVersion when it holds no repository, otherwise at schemaTokenRepoIDs
// (its repositories given IDs), from where the re-key moves its keys by name
// in the same Open. dir must exist.
func Open(ctx context.Context, dir string) (*Store, error) {
	db, err := kv.Open(ctx, dir, kvOptions)
	if err != nil {
		return nil, fmt.Errorf("open ermite-kv in %s: %w", dir, err)
	}
	s := &Store{db: db, locks: new(numberLocks)}
	if err := s.checkSchema(ctx); err != nil {
		_ = db.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	// Part of the schema 3 upgrade: the index of the open merge requests.
	if err := s.BuildOpenIndex(ctx); err != nil {
		_ = db.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	if err := s.buildReleaseLatestIndex(ctx); err != nil {
		_ = db.Close(context.WithoutCancel(ctx))
		return nil, err
	}
	return s, nil
}

// Close stops the database after the writes in progress.
func (s *Store) Close(ctx context.Context) error {
	if err := s.db.Close(ctx); err != nil {
		return fmt.Errorf("close ermite-kv: %w", err)
	}
	return nil
}

// Check reports whether the database accepts writes. It returns the failure
// once ermite-kv is closed or failed, and writes nothing.
//
// ermite-kv has no state accessor, and an empty batch sent through Apply would
// queue behind the writes in progress. Apply looks at the state of the database
// before it looks at its context, though, and an ended context stops it before
// the writer channel: Apply on a cancelled context therefore answers ErrClosed
// or ErrFailed when the database is stopped, and context.Canceled when it is
// healthy, without waiting for the writer.
func (s *Store) Check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	probe, cancel := context.WithCancel(context.WithoutCancel(ctx))
	cancel()
	var b kv.Batch
	if _, err := s.db.Apply(probe, &b); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("ermite-kv: %w", err)
	}
	return nil
}

// refuseNewer is the check of a build that supports up to schema supported:
// ErrSchemaTooNew when it finds a higher one.
func refuseNewer(found, supported uint32) error {
	if found > supported {
		return fmt.Errorf("%w: found %d, supported %d", ErrSchemaTooNew, found, supported)
	}
	return nil
}

func (s *Store) checkSchema(ctx context.Context) error {
	log := zerowrap.FromCtx(ctx)
	key := []byte(schemaKey)
	// One round per step of the longest upgrade, plus room for conflicts.
	for range 12 {
		item, ok := s.db.Get(ctx, key)
		if !ok {
			// The schema key predates the tokens, so a store without it
			// holds no token to bind: the repositories only need IDs.
			if err := s.upgradeRepoIDs(ctx); errors.Is(err, kv.ErrConflict) {
				continue
			} else if err != nil {
				return err
			}
			// A store with repositories has its keys by name: the re-key
			// moves them on the next round. One without any has nothing
			// to move and starts at the current schema.
			var initial uint32 = SchemaVersion
			for range s.db.Snapshot(ctx).Prefix(ctx, []byte(repoPrefix)) {
				initial = schemaTokenRepoIDs
				break
			}
			var b kv.Batch
			b.RequireAbsent(key)
			b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: initial}))
			_, err := s.db.Apply(ctx, &b)
			if errors.Is(err, kv.ErrConflict) {
				continue // written meanwhile: read it
			}
			if err != nil {
				return fmt.Errorf("write storage schema: %w", err)
			}
			log.Info().Uint32("schema", initial).Msg("storage schema initialized")
			if initial < SchemaVersion {
				continue
			}
			// No repository, so any key under a re-keyed prefix belongs to
			// none: report it, as the re-key does (see rekeyOrphans).
			warnRekeyOrphans(ctx, s.db.Snapshot(ctx))
			return nil
		}
		var sv storagepb.SchemaVersion
		if err := proto.Unmarshal(item.Value, &sv); err != nil {
			return fmt.Errorf("decode storage schema: %w", err)
		}
		if err := refuseNewer(sv.GetVersion(), SchemaVersion); err != nil {
			return err
		}
		if sv.GetVersion() == 0 {
			return fmt.Errorf("decode storage schema: invalid version 0")
		}
		if sv.GetVersion() >= schemaTokenRepoIDs && sv.GetVersion() < schemaRekeyed {
			// The re-key commits its own batches (see rekeyRepos).
			if err := s.rekeyRepos(ctx, item, sv.GetVersion()); err != nil && !errors.Is(err, kv.ErrConflict) {
				return err
			}
			continue // re-keyed, or changed meanwhile: read it again
		}
		if sv.GetVersion() == schemaDirsPending {
			// The Git directories move after Open (see FinishRepoDirs).
			log.Info().Uint32("schema", sv.GetVersion()).Msg("storage schema checked, repository directories to move")
			return nil
		}
		if sv.GetVersion() < SchemaVersion {
			// Older data stays readable as it is (the changes are additive);
			// the new version is recorded so that older builds refuse it.
			// The tokens are upgraded in the same batch, so that a crash
			// leaves the old version and the upgrade runs again. The
			// per-record rewrites of schemas 15 and 16 can outgrow one batch:
			// they commit in chunks before it, each safe to run again and
			// each readable by the previous build, which may open the store
			// until the new version is recorded (schema 16 keeps the token
			// names that a schema 15 build limits by).
			target := uint32(schemaTokenRepoIDs)
			switch {
			case sv.GetVersion() < 4:
				target = 4
			case sv.GetVersion() == 4:
				target = 5
			case sv.GetVersion() == 5:
				// Its own batch: the journal:read upgrade must read the
				// tokens with release:write already granted.
				target = 6
			case sv.GetVersion() < schemaRepoIDs:
				target = schemaRepoIDs
			case sv.GetVersion() == schemaRekeyed:
				target = schemaDirsPending
			}
			if target == schemaRepoIDs {
				if err := s.upgradeRepoIDs(ctx); errors.Is(err, kv.ErrConflict) {
					continue // changed meanwhile: read it again
				} else if err != nil {
					return err
				}
			}
			if target == schemaTokenRepoIDs {
				if err := s.upgradeTokenRepoLimits(ctx); errors.Is(err, kv.ErrConflict) {
					continue // changed meanwhile: read it again
				} else if err != nil {
					return err
				}
			}
			var b kv.Batch
			b.RequireVersion(key, item.Version)
			if sv.GetVersion() < 4 {
				if err := s.upgradeTokens(ctx, &b); err != nil {
					return err
				}
			}
			if sv.GetVersion() == 4 {
				if err := s.upgradeForceMergeTokens(ctx, &b); err != nil {
					return err
				}
			}
			if sv.GetVersion() == 5 {
				if err := s.upgradeReleaseTokens(ctx, &b); err != nil {
					return err
				}
			}
			if target == schemaRepoIDs && sv.GetVersion() < 13 {
				if err := s.upgradeDepsRecords(ctx, &b, sv.GetVersion()); err != nil {
					return err
				}
			}
			if target == schemaRepoIDs && sv.GetVersion() < 8 {
				if err := s.upgradeResolvedIssues(ctx, &b); err != nil {
					return err
				}
			}
			if sv.GetVersion() >= 6 && sv.GetVersion() < 10 {
				if err := s.upgradeJournalTokens(ctx, &b); err != nil {
					return err
				}
			}
			if sv.GetVersion() >= 10 && sv.GetVersion() < 14 {
				if err := s.upgradeReleaseDraftTokens(ctx, &b); err != nil {
					return err
				}
			}
			if target == schemaRepoIDs && sv.GetVersion() >= 6 && sv.GetVersion() < 14 {
				if err := s.upgradeReleasesEverPublished(ctx, &b); err != nil {
					return err
				}
			}
			b.Put(key, mustMarshal(&storagepb.SchemaVersion{Version: target}))
			_, err := s.db.Apply(ctx, &b)
			if errors.Is(err, kv.ErrConflict) {
				continue // changed meanwhile: read it again
			}
			if err != nil {
				return fmt.Errorf("upgrade storage schema: %w", err)
			}
			log.Info().Uint32("from", sv.GetVersion()).Uint32("schema", target).Msg("storage schema upgraded")
			if target < SchemaVersion {
				continue
			}
			return nil
		}
		log.Info().Uint32("schema", sv.GetVersion()).Msg("storage schema checked")
		return nil
	}
	return errors.New("write storage schema: concurrent initialization did not settle")
}

// upgradeChunks commits the idempotent per-record rewrites of an upgrade in
// chunks of about upgradeChunkBytes, so that a large store never exceeds
// ermite-kv's batch limit. Each chunk requires every record it rewrites to be
// at the version read, and the rewrites skip the records already converted: a
// crash between chunks leaves the old schema, and the next start resumes.
type upgradeChunks struct {
	db   *kv.DB
	b    kv.Batch
	size int
}

// upgradeOpOverhead covers the kind byte and the length prefixes of an op.
const upgradeOpOverhead = 1 + 2*binary.MaxVarintLen64

// put rewrites key, read at version, to value.
func (c *upgradeChunks) put(key []byte, version uint64, value []byte) {
	c.b.RequireVersion(key, version)
	c.b.Put(key, value)
	c.size += len(key) + len(value) + upgradeOpOverhead
}

// require adds the precondition that key is still at version.
func (c *upgradeChunks) require(key []byte, version uint64) {
	c.b.RequireVersion(key, version)
}

// delete removes key.
func (c *upgradeChunks) delete(key []byte) {
	c.b.Delete(key)
	c.size += len(key) + upgradeOpOverhead
}

// next ends a record: the ops of one record always share a chunk. It commits
// the chunk once it reaches upgradeChunkBytes.
func (c *upgradeChunks) next(ctx context.Context) error {
	if c.size < upgradeChunkBytes {
		return nil
	}
	return c.flush(ctx)
}

// flush commits the pending chunk.
func (c *upgradeChunks) flush(ctx context.Context) error {
	if c.b.Len() == 0 {
		return nil
	}
	if _, err := c.db.Apply(ctx, &c.b); err != nil {
		return fmt.Errorf("upgrade storage schema: commit chunk: %w", err)
	}
	c.b.Reset()
	c.size = 0
	return nil
}

func mustMarshal(m proto.Message) []byte {
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(m)
	if err != nil {
		panic(fmt.Sprintf("kvstore: marshal %T: %v", m, err)) // only for invalid UTF-8 strings, checked by callers
	}
	return b
}

// preIssueScopes are the nine original scopes, before mr:review and issue:write.
var preIssueScopes = []domain.Scope{
	domain.ScopeRepoRead, domain.ScopeRepoWrite, domain.ScopeRepoAdmin,
	domain.ScopeMRWrite, domain.ScopeMRMerge,
	domain.ScopeCIWrite, domain.ScopeSecretsWrite, domain.ScopeRunnerRegister,
	domain.ScopeTokenAdmin,
}

// upgradeTokens adds to b the schema 4 upgrade of the tokens: a token that
// holds all of preIssueScopes, limited to no repository and no branch prefix,
// had the owner rights, which schema 4 needed mr:review and issue:write
// for, so it gets each of them if missing (this is no escalation). Every other
// token is left as it is. The batch requires each token to be at the version it
// was read at.
func (s *Store) upgradeTokens(ctx context.Context, b *kv.Batch) error {
	return s.upgradeTokenScopes(ctx, b, preIssueScopes, []domain.Scope{domain.ScopeMRReview, domain.ScopeIssueWrite})
}

// preForceMergeScopes are the eleven scopes of schema 4, before mr:force-merge.
var preForceMergeScopes = append(slices.Clone(preIssueScopes), domain.ScopeMRReview, domain.ScopeIssueWrite)

// upgradeForceMergeTokens adds to b the schema 5 upgrade of the tokens: a
// token that holds all of preForceMergeScopes, limited to no repository and no
// branch prefix, had the owner rights, which AllScopes also needs
// mr:force-merge for, so it gets it. Every other token is left as it is.
func (s *Store) upgradeForceMergeTokens(ctx context.Context, b *kv.Batch) error {
	return s.upgradeTokenScopes(ctx, b, preForceMergeScopes, []domain.Scope{domain.ScopeMRForceMerge})
}

// preReleaseScopes are the twelve scopes of schema 5, before release:write.
var preReleaseScopes = append(slices.Clone(preForceMergeScopes), domain.ScopeMRForceMerge)

// upgradeReleaseTokens adds to b the schema 6 upgrade of the tokens: a token
// that holds all of preReleaseScopes, limited to no repository and no branch
// prefix, had the owner rights, which AllScopes also needs release:write for,
// so it gets it. Restricted or partial tokens are left as they are.
func (s *Store) upgradeReleaseTokens(ctx context.Context, b *kv.Batch) error {
	return s.upgradeTokenScopes(ctx, b, preReleaseScopes, []domain.Scope{domain.ScopeReleaseWrite})
}

// preJournalScopes are the thirteen scopes of schemas 6 to 9, before journal:read.
var preJournalScopes = append(slices.Clone(preReleaseScopes), domain.ScopeReleaseWrite)

// upgradeJournalTokens adds to b the schema 10 upgrade of the tokens: a token
// that holds all of preJournalScopes, limited to no repository and no branch
// prefix, had the owner rights, which AllScopes also needs journal:read for,
// so it gets it, together with release:draft (schema 14) since both are
// written in the same batch. Restricted or partial tokens are left as they are.
func (s *Store) upgradeJournalTokens(ctx context.Context, b *kv.Batch) error {
	return s.upgradeTokenScopes(ctx, b, preJournalScopes, []domain.Scope{domain.ScopeJournalRead, domain.ScopeReleaseDraft})
}

// preReleaseDraftScopes are the fourteen scopes of schemas 10 to 13, before release:draft.
var preReleaseDraftScopes = append(slices.Clone(preJournalScopes), domain.ScopeJournalRead)

// upgradeReleaseDraftTokens adds to b the schema 14 upgrade of the tokens: a
// token that holds all of preReleaseDraftScopes, limited to no repository and
// no branch prefix, had the owner rights, which AllScopes also needs
// release:draft for, so it gets it. Restricted or partial tokens are left as
// they are.
func (s *Store) upgradeReleaseDraftTokens(ctx context.Context, b *kv.Batch) error {
	return s.upgradeTokenScopes(ctx, b, preReleaseDraftScopes, []domain.Scope{domain.ScopeReleaseDraft})
}

// upgradeTokenScopes adds addedScopes to every unrestricted token that holds
// all of required. Extra scopes, even unknown ones, do not exclude a token:
// HasOwnerRights only asks for all the scopes, so such a superset was an
// owner token before the upgrade and must stay one after it.
func (s *Store) upgradeTokenScopes(ctx context.Context, b *kv.Batch, required, addedScopes []domain.Scope) error {
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(tokenPrefix)) {
		pb := &storagepb.Token{}
		if err := proto.Unmarshal(item.Value, pb); err != nil {
			return fmt.Errorf("upgrade token %s: %w", key, err)
		}
		if len(pb.GetRepos()) > 0 || pb.GetReposRestricted() || len(pb.GetRepoIds()) > 0 || len(pb.GetBranchPrefixes()) > 0 {
			continue
		}
		full := true
		for _, sc := range required {
			if !slices.Contains(pb.GetScopes(), sc.String()) {
				full = false
				break
			}
		}
		if !full {
			continue
		}
		added := false
		for _, sc := range addedScopes {
			if !slices.Contains(pb.GetScopes(), sc.String()) {
				pb.Scopes = append(pb.Scopes, sc.String())
				added = true
			}
		}
		if !added {
			continue
		}
		b.RequireVersion(slices.Clone(key), item.Version)
		b.Put(slices.Clone(key), mustMarshal(pb))
	}
	return nil
}

// upgradeReleasesEverPublished marks every release stored before schema 14 as
// ever published. A draft unpublished by a tag deletion kept no trace of its
// publication, so it cannot be told apart from a never-published draft; no
// token held release:draft before schema 14, so marking them all only keeps
// release:draft away from those older drafts.
func (s *Store) upgradeReleasesEverPublished(ctx context.Context, b *kv.Batch) error {
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte("rel/")) {
		pb := &storagepb.Release{}
		if err := proto.Unmarshal(item.Value, pb); err != nil {
			return fmt.Errorf("upgrade release %s: %w", key, err)
		}
		if pb.GetEverPublished() {
			continue
		}
		pb.EverPublished = true
		b.RequireVersion(slices.Clone(key), item.Version)
		b.Put(slices.Clone(key), mustMarshal(pb))
	}
	return nil
}

// upgradeResolvedIssues runs in the schema batch, without retroactive events or
// timestamp/index changes. Typical records are <1 KiB; the 16 MiB batch limit
// accommodates over 10k issues, consistent with the unchunked token upgrades.
func (s *Store) upgradeResolvedIssues(ctx context.Context, b *kv.Batch) error {
	count := 0
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(issuePrefix)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pb storagepb.Issue
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return fmt.Errorf("upgrade issue %s: %w", key, err)
		}
		if pb.GetState() != storagepb.IssueState_ISSUE_STATE_CLOSED || pb.GetClosedByMergeRequest() == 0 {
			continue
		}
		pb.State = storagepb.IssueState_ISSUE_STATE_RESOLVED
		b.RequireVersion(key, item.Version)
		b.Put(key, mustMarshal(&pb))
		count++
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Int("count", count).Msg("merge-closed issues upgraded to resolved")
	return ctx.Err()
}

// depsUpgradeError is the reason of an applying record that the schema 11 or
// 12 upgrade meets: its in-memory job was lost with the previous process.
const depsUpgradeError = "interrupted by an upgrade: open the merge request again"

// upgradeDepsRecords runs once in the schema batch (schemas 11 to 13): the record of a job
// that was applying fails, because the job lived in memory and is gone, and a
// failed record keeps the first line of its error, not the log tail it held.
// There is one record per repository, far below the batch limit. Idempotent.
func (s *Store) upgradeDepsRecords(ctx context.Context, b *kv.Batch, from uint32) error {
	for key, item := range s.db.Snapshot(ctx).Prefix(ctx, []byte(depsPendPrefix)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pb storagepb.RepoDeps
		if err := proto.Unmarshal(item.Value, &pb); err != nil {
			return fmt.Errorf("upgrade deps record %s: %w", key, err)
		}
		changed := false
		if from < 11 && len(pb.GetBatches()) == 0 {
			// The job lived in memory: its id means nothing any more.
			changed = pb.GetJobId() != ""            //nolint:staticcheck // the deprecated field is what the upgrade clears
			pb.JobId = ""                            //nolint:staticcheck // idem
			switch domain.DepsState(pb.GetState()) { //nolint:staticcheck // the schema upgrade reads the deprecated fields
			case domain.DepsApplying:
				pb.State, pb.Error, changed = int32(domain.DepsFailed), depsUpgradeError, true //nolint:staticcheck // the schema upgrade reads the deprecated fields
			case domain.DepsFailed:
				if first, _, cut := strings.Cut(pb.GetError(), "\n"); cut { //nolint:staticcheck // the schema upgrade reads the deprecated fields
					pb.Error, changed = first, true //nolint:staticcheck // the schema upgrade reads the deprecated fields
				}
			}
		}
		if from < 12 && len(pb.GetBatches()) == 0 {
			state, reason := pb.GetState(), pb.GetError() //nolint:staticcheck // the schema upgrade reads the deprecated fields
			if domain.DepsState(state) == domain.DepsApplying {
				state, reason = int32(domain.DepsFailed), depsUpgradeError
			}
			pb.Batches = []*storagepb.DepBatch{{Updates: pb.GetUpdates(), State: state, Error: reason, RunId: pb.GetRunId(), RunUpdates: pb.GetRunUpdates(), Mr: pb.GetMr(), MrVersions: pb.GetMrVersions()}} //nolint:staticcheck // the schema upgrade reads the deprecated fields
			pb.Updates, pb.State, pb.Error, pb.RunId, pb.RunUpdates, pb.Mr, pb.MrVersions = nil, 0, "", 0, nil, 0, nil                                                                                        //nolint:staticcheck // the schema upgrade reads the deprecated fields
			changed = true
		}
		if from < 13 && upgradeDepsFamilies(&pb) {
			changed = true
		}
		if !changed {
			continue
		}
		b.RequireVersion(slices.Clone(key), item.Version)
		b.Put(slices.Clone(key), mustMarshal(&pb))
	}
	return ctx.Err()
}

// upgradeDepsFamilies moves the per-dependency major batches of schema 12 to
// their family batch (domain.FamilyBatchKey). A batch keeps its branch: an
// empty Branch is set to the old key's. Within a family, the batch holding a
// merge request (or a run) with the lowest MR number takes the family key; the
// other holders keep their old key until their merge request ends. Batches
// that hold nothing merge their updates into the family batch. It reports
// whether pb changed.
func upgradeDepsFamilies(pb *storagepb.RepoDeps) bool {
	var split []domain.DepName
	for _, n := range pb.GetSplitOut() {
		split = append(split, domain.DepName{Ecosystem: domain.DepsEcosystem(n.GetEcosystem()), Name: n.GetName()})
	}
	familyOf := func(bt *storagepb.DepBatch) (domain.DepBatchKey, bool) {
		for _, ups := range [][]*storagepb.DepUpdate{bt.GetUpdates(), bt.GetMrUpdates(), bt.GetRunUpdates()} {
			if len(ups) != 0 {
				return domain.FamilyBatchKey(decodeDepUpdate(ups[0]), split), true
			}
		}
		if refs := bt.GetMrVersions(); len(refs) != 0 {
			return domain.FamilyBatchKey(domain.DepUpdate{DepRef: decodeDepRef(refs[0])}, split), true
		}
		return "", false
	}
	holds := func(bt *storagepb.DepBatch) bool {
		st := domain.DepsState(bt.GetState())
		return bt.GetMr() != 0 || st == domain.DepsApplying || st == domain.DepsQueued
	}
	groups := map[domain.DepBatchKey][]*storagepb.DepBatch{}
	var order []domain.DepBatchKey
	changed := false
	for _, bt := range pb.GetBatches() {
		if bt.GetKey() == "" || strings.HasPrefix(bt.GetKey(), "major:") {
			continue
		}
		fam, ok := familyOf(bt)
		if !ok {
			continue
		}
		if bt.GetBranch() == "" {
			bt.Branch, changed = domain.DepBatchKey(bt.GetKey()).Branch(), true
		}
		if _, seen := groups[fam]; !seen {
			order = append(order, fam)
		}
		groups[fam] = append(groups[fam], bt)
	}
	drop := map[*storagepb.DepBatch]bool{}
	for _, fam := range order {
		members := groups[fam]
		var target *storagepb.DepBatch
		for _, bt := range pb.GetBatches() {
			if bt.GetKey() == string(fam) {
				target = bt // already there (a family key from a split)
			}
		}
		if target == nil {
			for _, bt := range members {
				if holds(bt) && (target == nil || mrRank(bt) < mrRank(target)) {
					target = bt
				}
			}
		}
		for _, bt := range members {
			if target == nil {
				target = bt
			}
			if bt == target {
				bt.Key, changed = string(fam), true
				continue
			}
			if holds(bt) {
				continue // keeps its old key until its merge request ends
			}
			target.Updates = append(target.Updates, bt.GetUpdates()...)
			drop[bt], changed = true, true
		}
	}
	if len(drop) != 0 {
		pb.Batches = slices.DeleteFunc(pb.Batches, func(bt *storagepb.DepBatch) bool { return drop[bt] })
	}
	return changed
}

// mrRank orders the batches holding a merge request by number, the ones
// holding only a run after them.
func mrRank(bt *storagepb.DepBatch) int64 {
	if bt.GetMr() == 0 {
		return math.MaxInt64
	}
	return bt.GetMr()
}
