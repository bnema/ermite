// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

func openStore(t *testing.T, dir string) *kvstore.Store {
	t.Helper()
	ctx := context.Background()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	return s
}

func name(t *testing.T, s string) domain.RepoName {
	t.Helper()
	n, err := domain.ParseRepoName(s)
	require.NoError(t, err)
	return n
}

var created = time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)

func TestCreateGetListUpdateDelete(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())

	b := domain.Repo{ID: domain.NewRepoID(), Name: name(t, "b"), Description: "second", Topics: []string{"cli", "go"}, Visibility: domain.VisibilityPublic, CreatedAt: created, Settings: domain.DefaultRepoSettings()}
	a := domain.Repo{ID: domain.NewRepoID(), Name: name(t, "a"), Visibility: domain.VisibilityPrivate, CreatedAt: created, PushedAt: created.Add(time.Hour), ActiveAt: created.Add(2 * time.Hour), Settings: domain.DefaultRepoSettings()}
	require.NoError(t, s.Create(ctx, b))
	require.NoError(t, s.Create(ctx, a))

	got, err := s.Get(ctx, b.Name)
	require.NoError(t, err)
	assert.Equal(t, b, got)
	got, err = s.Get(ctx, a.Name)
	require.NoError(t, err)
	assert.Equal(t, a, got)
	assert.True(t, got.PushedAt.Equal(a.PushedAt))
	assert.True(t, got.ActiveAt.Equal(a.ActiveAt))

	list, err := s.List(ctx)
	require.NoError(t, err)
	assert.Equal(t, []domain.Repo{a, b}, list)

	err = s.Create(ctx, b)
	assert.ErrorIs(t, err, domain.ErrAlreadyExists)

	b.Description = "changed"
	b.Topics = []string{"forge"}
	b.Visibility = domain.VisibilityPrivate
	_, err = s.MutateNamedForTest(ctx, b.Name, func(r *domain.Repo) (bool, error) { *r = b; return true, nil })
	require.NoError(t, err)
	got, err = s.Get(ctx, b.Name)
	require.NoError(t, err)
	assert.Equal(t, b, got)

	b.Topics = nil
	_, err = s.MutateNamedForTest(ctx, b.Name, func(r *domain.Repo) (bool, error) { *r = b; return true, nil })
	require.NoError(t, err)
	got, err = s.Get(ctx, b.Name)
	require.NoError(t, err)
	assert.Nil(t, got.Topics, "cleared topics read back as nil")

	require.NoError(t, s.DeleteNamedForTest(ctx, b.Name))
	_, err = s.Get(ctx, b.Name)
	assert.ErrorIs(t, err, domain.ErrNotFound)
	require.NoError(t, s.DeleteNamedForTest(ctx, b.Name), "deleting a missing repository is not an error")
	_, err = s.MutateNamedForTest(ctx, b.Name, func(r *domain.Repo) (bool, error) { return true, nil })
	assert.ErrorIs(t, err, domain.ErrNotFound)

	_, err = s.Get(ctx, name(t, "never"))
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestMutateRejectsRepoIDChange(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	r := domain.Repo{ID: domain.NewRepoID(), Name: name(t, "tools"), Visibility: domain.VisibilityPrivate, Settings: domain.DefaultRepoSettings()}
	require.NoError(t, s.Create(ctx, r))

	for _, changed := range []bool{true, false} {
		_, err := s.MutateNamedForTest(ctx, r.Name, func(repo *domain.Repo) (bool, error) {
			repo.ID = ""
			return changed, nil
		})
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
	got, err := s.Get(ctx, r.Name)
	require.NoError(t, err)
	assert.Equal(t, r, got)
}

func TestCreateRejectsInvalidValues(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	n := name(t, "x")

	assert.ErrorIs(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: "secret"}), domain.ErrInvalidVisibility)
	assert.ErrorIs(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Visibility: domain.VisibilityPublic}), domain.ErrInvalidName)
	assert.Error(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Visibility: domain.VisibilityPublic, Description: "\xff"}))
	list, err := s.List(ctx)
	require.NoError(t, err)
	assert.Empty(t, list)
}

func TestConcurrentCreateSameName(t *testing.T) {
	ctx := context.Background()
	s := openStore(t, t.TempDir())
	n := name(t, "tools")

	const workers = 16
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: n, Description: fmt.Sprint(i), Visibility: domain.VisibilityPrivate, CreatedAt: created})
		}()
	}
	wg.Wait()
	close(errs)
	ok, exists := 0, 0
	for err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrAlreadyExists):
			exists++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, ok)
	assert.Equal(t, workers-1, exists)
}

func TestPersistsAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	r := domain.Repo{ID: domain.NewRepoID(), Name: name(t, "keep"), Visibility: domain.VisibilityPublic, CreatedAt: created, Settings: domain.DefaultRepoSettings()}
	require.NoError(t, s.Create(ctx, r))
	require.NoError(t, s.Close(ctx))

	s2 := openStore(t, dir)
	got, err := s2.Get(ctx, r.Name)
	require.NoError(t, err)
	assert.Equal(t, r, got)
}

func TestCheck(t *testing.T) {
	ctx := context.Background()
	s, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	require.NoError(t, s.Check(ctx))

	// The caller's own cancellation is reported, not mistaken for health.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	assert.ErrorIs(t, s.Check(cancelled), context.Canceled)

	require.NoError(t, s.Close(ctx))
	assert.ErrorIs(t, s.Check(ctx), kv.ErrClosed)
}

func TestOpenLockedDirectory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	_ = openStore(t, dir)
	_, err := kvstore.Open(ctx, dir)
	assert.ErrorIs(t, err, kv.ErrLocked)
}

// putRaw writes a value with ermite-kv directly, bypassing the store.
func putRaw(t *testing.T, dir, key string, val []byte) {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	var b kv.Batch
	b.Put([]byte(key), val)
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
	require.NoError(t, db.Close(ctx))
}

func rawGet(t *testing.T, dir, key string) ([]byte, bool) {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { _ = db.Close(ctx) }()
	item, ok := db.Get(ctx, []byte(key))
	return item.Value, ok
}

func readSchema(t *testing.T, dir string) uint32 {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { _ = db.Close(ctx) }()
	item, ok := db.Get(ctx, []byte("meta/schema"))
	require.True(t, ok, "meta/schema missing")
	var sv storagepb.SchemaVersion
	require.NoError(t, proto.Unmarshal(item.Value, &sv))
	return sv.GetVersion()
}

func TestSchema15BackfillsRepoIDs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 14}))
	putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old", Description: "legacy metadata"}))
	putRaw(t, dir, "repo/other", mustProto(t, &storagepb.Repo{Name: "other"}))
	id := domain.NewRepoID()
	putRaw(t, dir, "repo/assigned", mustProto(t, &storagepb.Repo{Name: "assigned", Id: string(id)}))

	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close(ctx) })
	before, err := s.List(ctx)
	require.NoError(t, err)
	require.Len(t, before, 3)
	assert.Equal(t, id, before[0].ID, "an existing ID is not migrated")
	assert.Equal(t, "legacy metadata", before[1].Description)
	ids := make(map[domain.RepoID]bool)
	for _, repo := range before {
		assert.Regexp(t, `^[0-9a-f]{32}$`, string(repo.ID))
		assert.False(t, ids[repo.ID], "each repo gets its own ID")
		ids[repo.ID] = true
	}
	require.NoError(t, s.Close(ctx))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))

	reopened := openStore(t, dir)
	after, err := reopened.List(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

// A corrupt repository stops the backfill before the schema moves; a small
// store fits one chunk, so nothing is written.
func TestSchema15RepoIDBackfillStopsOnCorruptRecord(t *testing.T) {
	dir := t.TempDir()
	legacy := mustProto(t, &storagepb.Repo{Name: "old"})
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 14}))
	putRaw(t, dir, "repo/old", legacy)
	putRaw(t, dir, "repo/z-corrupt", []byte{0xff})

	_, err := kvstore.Open(context.Background(), dir)
	require.ErrorContains(t, err, "repo/z-corrupt")
	assert.Equal(t, uint32(14), readSchema(t, dir))
	got, ok := rawGet(t, dir, "repo/old")
	require.True(t, ok)
	assert.Equal(t, legacy, got)
}

func TestSchema(t *testing.T) {
	ctx := context.Background()

	t.Run("missing is written as the current version", func(t *testing.T) {
		dir := t.TempDir()
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaVersion), readSchema(t, dir))
	})

	t.Run("current is accepted and kept", func(t *testing.T) {
		dir := t.TempDir()
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))
		s, err = kvstore.Open(ctx, dir)
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaVersion), readSchema(t, dir))
	})

	t.Run("version 1 is upgraded to the current one, its data kept", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 1}))
		putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old", Visibility: storagepb.Visibility_VISIBILITY_PUBLIC}))
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		got, err := s.Get(ctx, name(t, "old"))
		require.NoError(t, err)
		assert.Equal(t, "old", got.Name.String())
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	})

	t.Run("version 2 is upgraded to the current one, its runs kept", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 2}))
		putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old", Visibility: storagepb.Visibility_VISIBILITY_PUBLIC}))
		// A run written by a schema 2 build (no head sha), and a retained pull_request
		// run that has one: both must read back after the upgrade.
		putRaw(t, dir, "run/old/00000000000000000001", mustProto(t, &storagepb.CIRun{
			Repo: "old", Id: 1, Number: 1, Attempt: 1, Event: "push", Ref: "refs/heads/main", Sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			Status: storagepb.CIStatus_CI_STATUS_COMPLETED,
		}))
		putRaw(t, dir, "run/old/00000000000000000002", mustProto(t, &storagepb.CIRun{
			Repo: "old", Id: 2, Number: 2, Attempt: 1, Event: "pull_request", Ref: "refs/pull/1/merge",
			Sha: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", HeadSha: "cccccccccccccccccccccccccccccccccccccccc",
			Status: storagepb.CIStatus_CI_STATUS_COMPLETED,
		}))
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		got, err := s.Get(ctx, name(t, "old"))
		require.NoError(t, err)
		assert.Equal(t, "old", got.Name.String())
		old, err := s.CI().GetRun(ctx, s.CI().RepoIDForTest(t, name(t, "old")), 1)
		require.NoError(t, err)
		assert.Equal(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", old.Sha)
		assert.Empty(t, old.HeadSha)
		assert.Equal(t, old.Sha, old.CheckSha(), "a run without a head sha keeps its checks on its commit")
		pr, err := s.CI().GetRun(ctx, s.CI().RepoIDForTest(t, name(t, "old")), 2)
		require.NoError(t, err)
		assert.Equal(t, "pull_request", pr.Event)
		assert.Equal(t, "cccccccccccccccccccccccccccccccccccccccc", pr.HeadSha)
		assert.Equal(t, pr.HeadSha, pr.CheckSha(), "the checks of a pull_request run are on the head")
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	})

	t.Run("version 2 is upgraded to the current one, its data kept", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 2}))
		putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old", Visibility: storagepb.Visibility_VISIBILITY_PUBLIC}))
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		_, err = s.Get(ctx, name(t, "old"))
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))
		assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	})

	// Downgrade guard: once a build with reusable workflows has opened the data
	// (and may have stored calls), a build that knows schema 2 only must refuse
	// it; it does so for any version above its own (ErrSchemaTooNew), which is
	// the version 3 this build writes.
	t.Run("data written by this build is above schema 2", func(t *testing.T) {
		dir := t.TempDir()
		s, err := kvstore.Open(ctx, dir)
		require.NoError(t, err)
		require.NoError(t, s.Close(ctx))
		assert.Greater(t, readSchema(t, dir), uint32(2), "a build that supports 2 refuses it")
	})

	t.Run("newer stops startup and releases the lock", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: kvstore.SchemaVersion + 1}))
		_, err := kvstore.Open(ctx, dir)
		require.ErrorIs(t, err, kvstore.ErrSchemaTooNew)
		assert.Equal(t, uint32(kvstore.SchemaVersion+1), readSchema(t, dir), "the lock was released and the value kept")
	})

	t.Run("garbage and zero are errors", func(t *testing.T) {
		dir := t.TempDir()
		putRaw(t, dir, "meta/schema", []byte{0xff, 0xff, 0xff})
		_, err := kvstore.Open(ctx, dir)
		assert.Error(t, err)

		dir = t.TempDir()
		putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 0}))
		_, err = kvstore.Open(ctx, dir)
		assert.Error(t, err)
	})
}

func mustProto(t *testing.T, m proto.Message) []byte {
	t.Helper()
	b, err := proto.Marshal(m)
	require.NoError(t, err)
	return b
}

func TestUnspecifiedVisibilityReadsPrivate(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	putRaw(t, dir, "repo/odd", mustProto(t, &storagepb.Repo{Name: "odd"})) // visibility unset
	putRaw(t, dir, "repo/future", mustProto(t, &storagepb.Repo{Name: "future", Visibility: storagepb.Visibility(42)}))
	s := openStore(t, dir)

	for _, n := range []string{"odd", "future"} {
		got, err := s.Get(ctx, name(t, n))
		require.NoError(t, err)
		assert.Equal(t, domain.VisibilityPrivate, got.Visibility, n)
	}
}

func TestCorruptRepoValue(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: kvstore.SchemaVersion}))
	putRaw(t, dir, "repo/bad", []byte{0xff, 0xff})
	putRaw(t, dir, "repo/mismatch", mustProto(t, &storagepb.Repo{Name: "Not Valid"}))
	s := openStore(t, dir)

	_, err := s.Get(ctx, name(t, "bad"))
	assert.Error(t, err)
	_, err = s.Get(ctx, name(t, "mismatch"))
	assert.ErrorIs(t, err, domain.ErrInvalidName)
	_, err = s.List(ctx)
	assert.Error(t, err)
}

func TestRepoWithoutTopicsReadsNil(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	putRaw(t, dir, "repo/old", mustProto(t, &storagepb.Repo{Name: "old", Visibility: storagepb.Visibility_VISIBILITY_PUBLIC}))
	putRaw(t, dir, "repo/new", mustProto(t, &storagepb.Repo{Name: "new", Visibility: storagepb.Visibility_VISIBILITY_PUBLIC, Topics: []string{"a", "b"}}))
	s := openStore(t, dir)

	old, err := s.Get(ctx, name(t, "old"))
	require.NoError(t, err)
	assert.Nil(t, old.Topics)
	got, err := s.Get(ctx, name(t, "new"))
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, got.Topics)
}

func TestSchema6TokenUpgrade(t *testing.T) {
	ctx := context.Background()
	for _, from := range []uint32{3, 4, 5} {
		t.Run(fmt.Sprint(from), func(t *testing.T) {
			dir := t.TempDir()
			putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: from}))
			all := domain.AllScopes()
			scopes := make([]string, 0, len(all)-1)
			for _, sc := range all {
				if sc != domain.ScopeReleaseWrite {
					scopes = append(scopes, sc.String())
				}
			}
			for _, tc := range []struct {
				id              string
				scopes          []string
				repos, prefixes []string
				upgraded        bool
			}{
				{id: "full", scopes: scopes, upgraded: true},
				{id: "partial", scopes: []string{"repo:read"}},
				{id: "missing-review", scopes: func() []string {
					var out []string
					for _, s := range scopes {
						if s != "mr:review" {
							out = append(out, s)
						}
					}
					return out
				}(), upgraded: from < 4},
				{id: "repo", scopes: scopes, repos: []string{"a"}},
				{id: "branch", scopes: scopes, prefixes: []string{"bot/"}},
			} {
				putRaw(t, dir, "token/"+tc.id, mustProto(t, &storagepb.Token{Id: tc.id, Scopes: tc.scopes, Repos: tc.repos, BranchPrefixes: tc.prefixes}))
			}
			s, err := kvstore.Open(ctx, dir)
			require.NoError(t, err)
			require.NoError(t, s.Close(ctx))
			assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
			db, err := kv.Open(ctx, dir, kv.Options{})
			require.NoError(t, err)
			defer func() { _ = db.Close(ctx) }()
			for _, id := range []string{"full", "partial", "missing-review", "repo", "branch"} {
				item, ok := db.Get(ctx, []byte("token/"+id))
				require.True(t, ok)
				var pb storagepb.Token
				require.NoError(t, proto.Unmarshal(item.Value, &pb))
				if id == "full" || (id == "missing-review" && from < 4) {
					assert.Contains(t, pb.Scopes, "release:write")
				} else {
					assert.NotContains(t, pb.Scopes, "release:write")
				}
			}
		})
	}
}

// Schema 11 fails the records left applying by an in-memory job, cuts the
// error of the failed ones to its first line, clears the job id and leaves the
// other records alone. Running it again changes nothing.
func TestSchema12UpgradesDepsRecords(t *testing.T) {
	for _, from := range []uint32{9, 10, 11} {
		t.Run(fmt.Sprint(from), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: from}))
			var previous []string
			for _, sc := range domain.AllScopes() {
				if sc != domain.ScopeJournalRead {
					previous = append(previous, sc.String())
				}
			}
			// Deliberately missing journal:read: schema 9 must grant it, while
			// schema 10 must not rerun that migration, even for an eligible token.
			putRaw(t, dir, "token/owner", mustProto(t, &storagepb.Token{Id: "owner", Scopes: previous}))
			const (
				applying = int32(domain.DepsApplying)
				failed   = int32(domain.DepsFailed)
				idle     = int32(domain.DepsIdle)
			)
			ids := map[string]domain.RepoID{}
			for _, rec := range []*storagepb.RepoDeps{
				{Repo: "applying", State: applying, Mr: 3, JobId: "deps-0123456789abcdef", RunId: 17, RunUpdates: []*storagepb.DepUpdate{{Ref: &storagepb.DepRef{Name: "old", Version: "v2"}}}},
				{Repo: "failed", State: failed, Error: "the runner reported failure\nline two\nline three", JobId: "deps-fedcba9876543210"},
				{Repo: "oneline", State: failed, Error: "boom"},
				{Repo: "idle", State: idle, Mr: 9, Error: "kept\nas it is", Updates: []*storagepb.DepUpdate{{Ref: &storagepb.DepRef{Name: "pkg", Version: "v1"}}}, MrVersions: []*storagepb.DepRef{{Name: "pkg", Version: "v1"}}},
			} {
				// The record is by name in these schemas; the re-key moves it
				// under the ID of its repository.
				id := domain.NewRepoID()
				ids[rec.GetRepo()] = id
				putRaw(t, dir, "repo/"+rec.GetRepo(), mustProto(t, &storagepb.Repo{Name: rec.GetRepo(), Id: string(id)}))
				putRaw(t, dir, "dpend/"+rec.GetRepo(), mustProto(t, rec))
			}

			want := map[string]struct {
				state domain.DepsState
				err   string
				mr    int64
			}{
				"applying": {domain.DepsFailed, "interrupted by an upgrade: open the merge request again", 3},
				"failed":   {domain.DepsFailed, "the runner reported failure", 0},
				"oneline":  {domain.DepsFailed, "boom", 0},
				"idle":     {domain.DepsIdle, "kept\nas it is", 9},
			}
			for pass := range 2 {
				if pass == 1 {
					// Run the upgrade again on the upgraded records.
					putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: from}))
				}
				s, err := kvstore.Open(ctx, dir)
				require.NoError(t, err)
				for repo, w := range want {
					got, err := s.Deps().Get(ctx, s.Deps().RepoIDForTest(t, name(t, repo)))
					require.NoError(t, err)
					assert.Equal(t, w.state, got.Base().State, repo)
					wantErr := w.err
					if from == 11 && repo == "failed" {
						wantErr = "the runner reported failure\nline two\nline three"
					}
					assert.Equal(t, wantErr, got.Base().Error, repo)
					assert.Equal(t, w.mr, got.Base().MR, repo)
					if repo == "applying" {
						assert.Equal(t, int64(17), got.Base().RunID)
						require.Len(t, got.Base().RunUpdates, 1)
					} else {
						assert.Zero(t, got.Base().RunID, repo)
					}
					require.Len(t, got.Batches, 1)
					assert.Empty(t, got.Batches[0].Key)
					if repo == "idle" {
						require.Len(t, got.Base().Updates, 1)
						require.Len(t, got.Base().MRVersions, 1)
					}
				}
				require.NoError(t, s.Close(ctx))
				scopes := readTokenScopes(t, dir, "owner")["owner"]
				assert.Equal(t, from < 10, slices.Contains(scopes, "journal:read"))
				for repo := range want {
					raw, ok := rawGet(t, dir, "dpend/@"+string(ids[repo]))
					require.True(t, ok)
					var pb storagepb.RepoDeps
					require.NoError(t, proto.Unmarshal(raw, &pb))
					if from < 11 {
						assert.Empty(t, pb.GetJobId(), repo+": the job id is gone") //nolint:staticcheck // the schema upgrade clears the deprecated fields
					}
					assert.Empty(t, pb.GetUpdates())    //nolint:staticcheck // the schema upgrade clears the deprecated fields
					assert.Zero(t, pb.GetState())       //nolint:staticcheck // idem
					assert.Empty(t, pb.GetError())      //nolint:staticcheck // idem
					assert.Zero(t, pb.GetRunId())       //nolint:staticcheck // idem
					assert.Empty(t, pb.GetRunUpdates()) //nolint:staticcheck // idem
					assert.Zero(t, pb.GetMr())          //nolint:staticcheck // idem
					assert.Empty(t, pb.GetMrVersions()) //nolint:staticcheck // idem
					require.Len(t, pb.GetBatches(), 1)
				}
				assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
			}
		})
	}
}

func TestUpgradeDepsFamilies(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	putRaw(t, dir, "meta/schema", mustProto(t, &storagepb.SchemaVersion{Version: 12}))
	up := func(dir, name string) *storagepb.DepUpdate {
		return &storagepb.DepUpdate{Ref: &storagepb.DepRef{Ecosystem: "gomod", Directory: dir, Name: name, Version: "v2.0.0"}, Current: "v1.0.0"}
	}
	oldKey := func(dir, name string) string { return "gomod/" + dir + "/" + name + "@v2" }
	otelA, otelB, otelC := up("", "go.opentelemetry.io/otel"), up("", "go.opentelemetry.io/otel/sdk"), up("tools", "go.opentelemetry.io/otel/trace")
	charm1, charm2 := up("", "github.com/charmbracelet/bubbletea"), up("", "github.com/charmbracelet/lipgloss")
	putRaw(t, dir, "repo/fam", mustProto(t, &storagepb.Repo{Name: "fam", Id: string(domain.NewRepoID())}))
	putRaw(t, dir, "dpend/fam", mustProto(t, &storagepb.RepoDeps{Repo: "fam", Batches: []*storagepb.DepBatch{
		{},
		// Two open MRs in one family: MR 4 wins, MR 8 keeps its key.
		{Key: oldKey("", "go.opentelemetry.io/otel/sdk"), Mr: 8, Updates: []*storagepb.DepUpdate{otelB}},
		{Key: oldKey("", "go.opentelemetry.io/otel"), Mr: 4, Updates: []*storagepb.DepUpdate{otelA}},
		{Key: oldKey("tools", "go.opentelemetry.io/otel/trace"), Updates: []*storagepb.DepUpdate{otelC}},
		// No MR: merged together.
		{Key: oldKey("", "github.com/charmbracelet/bubbletea"), Updates: []*storagepb.DepUpdate{charm1}},
		{Key: oldKey("", "github.com/charmbracelet/lipgloss"), Updates: []*storagepb.DepUpdate{charm2}, Branch: "custom"},
	}}))
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	got, err := s.Deps().Get(ctx, s.Deps().RepoIDForTest(t, name(t, "fam")))
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))
	assert.Equal(t, uint32(kvstore.SchemaDirsPendingForTest), readSchema(t, dir))
	byKey := map[domain.DepBatchKey]domain.DepBatch{}
	for _, b := range got.Batches {
		byKey[b.Key] = b
	}
	require.Len(t, byKey, 4)
	otel := byKey["major:gomod:go.opentelemetry.io/"]
	assert.Equal(t, int64(4), otel.MR)
	assert.Equal(t, domain.DepBatchKey(oldKey("", "go.opentelemetry.io/otel")).Branch(), otel.Branch)
	require.Len(t, otel.Updates, 2, "the batch without MR merged in")
	stale := byKey[domain.DepBatchKey(oldKey("", "go.opentelemetry.io/otel/sdk"))]
	assert.Equal(t, int64(8), stale.MR)
	assert.Equal(t, domain.DepBatchKey(oldKey("", "go.opentelemetry.io/otel/sdk")).Branch(), stale.Branch)
	charm := byKey["major:gomod:github.com/charmbracelet/"]
	assert.Zero(t, charm.MR)
	assert.Len(t, charm.Updates, 2)
	assert.Equal(t, domain.DepBatchKey(oldKey("", "github.com/charmbracelet/bubbletea")).Branch(), charm.Branch)
}

// Every stored repository has an ID: one without is refused.
func TestCreateRefusesARepositoryWithoutID(t *testing.T) {
	s := openStore(t, t.TempDir())
	err := s.Create(context.Background(), domain.Repo{Name: name(t, "noid"), Visibility: domain.VisibilityPrivate, CreatedAt: created})
	assert.ErrorIs(t, err, domain.ErrInvalid)
	_, err = s.Get(context.Background(), name(t, "noid"))
	assert.ErrorIs(t, err, domain.ErrNotFound)
}
