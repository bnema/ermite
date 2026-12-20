// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// warnings captures the records that slog.Default() takes while the test runs.
type warnings struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (w *warnings) Enabled(context.Context, slog.Level) bool { return true }
func (w *warnings) Handle(_ context.Context, r slog.Record) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.recs = append(w.recs, r.Clone())
	return nil
}
func (w *warnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *warnings) WithGroup(string) slog.Handler      { return w }

// attrs returns the attributes of the warnings whose message contains msg.
func (w *warnings) attrs(msg string) []map[string]string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []map[string]string
	for _, r := range w.recs {
		if r.Level != slog.LevelWarn || !strings.Contains(r.Message, msg) {
			continue
		}
		m := map[string]string{}
		r.Attrs(func(a slog.Attr) bool { m[a.Key] = a.Value.String(); return true })
		out = append(out, m)
	}
	return out
}

func captureWarnings(t *testing.T) *warnings {
	t.Helper()
	w := &warnings{}
	prev := slog.Default()
	slog.SetDefault(slog.New(w))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return w
}

func mrRecord(t *testing.T, n int64, title string) []byte {
	t.Helper()
	return mustProto(t, &storagepb.MergeRequest{
		Number: n, Title: title, SourceBranch: "feat/a", TargetBranch: "main",
		State: storagepb.MergeRequestState_MERGE_REQUEST_STATE_OPEN, Author: "a",
	})
}

// Two repositories sharing an ID would move to the same scope and mix: the
// re-key refuses the store before it writes anything, naming both records,
// whether it starts (16) or resumes (17, with a key already moved): the store
// is left byte for byte as it was.
func TestRekeyRefusesADuplicateRepositoryID(t *testing.T) {
	for _, schema := range []uint32{16, 17} {
		t.Run(fmt.Sprint(schema), func(t *testing.T) { testRekeyRefusesADuplicateRepositoryID(t, schema) })
	}
}

func testRekeyRefusesADuplicateRepositoryID(t *testing.T, schema uint32) {
	ctx := context.Background()
	dir := t.TempDir()
	id := string(domain.NewRepoID())
	vals := map[string][]byte{
		"meta/schema":         mustProto(t, &storagepb.SchemaVersion{Version: schema}),
		"repo/alpha":          mustProto(t, &storagepb.Repo{Name: "alpha", Id: id}),
		"repo/beta":           mustProto(t, &storagepb.Repo{Name: "beta", Id: id}),
		"mr/alpha/0000000001": mrRecord(t, 1, "alpha"),
		"mr/beta/0000000002":  mrRecord(t, 2, "beta"),
		"mrseq/alpha":         mustProto(t, &storagepb.Sequence{Last: 1}),
		"mrseq/beta":          mustProto(t, &storagepb.Sequence{Last: 2}),
	}
	if schema == 17 {
		// A key the interrupted run already moved.
		vals[kvstore.ScopePrefixForTest("mr/", domain.RepoID(id))+"0000000003"] = mrRecord(t, 3, "moved")
	}
	putRawMany(t, dir, vals)

	_, err := kvstore.Open(ctx, dir)
	require.Error(t, err)
	assert.ErrorContains(t, err, "repo/alpha")
	assert.ErrorContains(t, err, "repo/beta")
	assert.Equal(t, schema, readSchema(t, dir), "the schema is not bumped")
	assert.Equal(t, vals, rawPrefix(t, dir, ""), "the store is unchanged, byte for byte")
}

// The other checks of the repo/ index, each enough to stop the re-key before
// it writes anything.
func TestRekeyRefusesAnInvalidRepositoryIndex(t *testing.T) {
	ctx := context.Background()
	for label, rec := range map[string]struct {
		key string
		val []byte
	}{
		"undecodable":   {"repo/bad", []byte{0xff, 0xff}},
		"empty ID":      {"repo/noid", mustProto(t, &storagepb.Repo{Name: "noid"})},
		"name mismatch": {"repo/alias", mustProto(t, &storagepb.Repo{Name: "other", Id: string(domain.NewRepoID())})},
		"slash in ID":   {"repo/slash", mustProto(t, &storagepb.Repo{Name: "slash", Id: "a/b"})},
		"marker in ID":  {"repo/marker", mustProto(t, &storagepb.Repo{Name: "marker", Id: "@x"})},
	} {
		t.Run(label, func(t *testing.T) {
			dir := t.TempDir()
			putRawMany(t, dir, map[string][]byte{
				"meta/schema":      mustProto(t, &storagepb.SchemaVersion{Version: 16}),
				"repo/ok":          mustProto(t, &storagepb.Repo{Name: "ok", Id: string(domain.NewRepoID())}),
				"mr/ok/0000000001": mrRecord(t, 1, "ok"),
				rec.key:            rec.val,
			})
			_, err := kvstore.Open(ctx, dir)
			require.ErrorContains(t, err, rec.key)
			assert.Equal(t, uint32(16), readSchema(t, dir))
			_, ok := rawGet(t, dir, "mr/ok/0000000001")
			assert.True(t, ok, "nothing moved")
		})
	}
}

// Keys under a re-keyed prefix whose name no repository has are left where
// they are, one warning per prefix: the store opens at the final schema.
func TestRekeyWarnsAboutOrphanKeys(t *testing.T) {
	ctx := context.Background()
	for _, withSchema := range []bool{true, false} {
		t.Run(fmt.Sprint("schema key ", withSchema), func(t *testing.T) {
			w := captureWarnings(t)
			dir := t.TempDir()
			vals := map[string][]byte{
				"mr/old/0000000001": mrRecord(t, 1, "old"),
				"mr/old/0000000002": mrRecord(t, 2, "old"),
				"mrseq/old":         mustProto(t, &storagepb.Sequence{Last: 2}),
			}
			if withSchema {
				// A repository the re-key moves, next to the orphans.
				vals["meta/schema"] = mustProto(t, &storagepb.SchemaVersion{Version: 16})
				vals["repo/live"] = mustProto(t, &storagepb.Repo{Name: "live", Id: string(domain.NewRepoID())})
				vals["mr/live/0000000001"] = mrRecord(t, 1, "live")
			}
			putRawMany(t, dir, vals)

			s := openStore(t, dir)
			require.NoError(t, s.Close(ctx))
			want := uint32(kvstore.SchemaVersion) // no repository: no directory to move
			if withSchema {
				want = kvstore.SchemaDirsPendingForTest
			}
			assert.Equal(t, want, readSchema(t, dir))
			for _, k := range []string{"mr/old/0000000001", "mr/old/0000000002", "mrseq/old"} {
				got, ok := rawGet(t, dir, k)
				require.True(t, ok, k)
				assert.Equal(t, vals[k], got, k)
			}
			if withSchema {
				_, ok := rawGet(t, dir, "mr/live/0000000001")
				assert.False(t, ok, "the live repository moved")
			}
			got := map[string]string{}
			for _, a := range w.attrs("keys of no repository") {
				got[a["prefix"]] = a["keys"]
			}
			assert.Equal(t, map[string]string{"mr/": "2", "mrseq/": "1"}, got)
		})
	}
}

// The warnings go to the store's logger when the context carries one.
func TestRekeyWarnsThroughTheContextLogger(t *testing.T) {
	w := captureWarnings(t)
	var buf bytes.Buffer
	ctx := zerowrap.WithCtx(context.Background(), zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &buf}))
	dir := t.TempDir()
	putRaw(t, dir, "mrseq/old", mustProto(t, &storagepb.Sequence{Last: 2}))
	s, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, s.Close(ctx))
	assert.Contains(t, buf.String(), "keys of no repository")
	assert.Contains(t, buf.String(), `"prefix":"mrseq/"`)
	assert.Empty(t, w.attrs("keys of no repository"), "not twice")
}

// A repo/ record that does not decode keeps the index of open merge requests
// from being marked complete: the next open builds it again, and marks it
// once the record is repaired. The store opens all the same.
func TestOpenIndexIsNotMarkedWithAnUndecodableRepository(t *testing.T) {
	ctx := context.Background()
	w := captureWarnings(t)
	dir := t.TempDir()
	goodID, badID := domain.NewRepoID(), domain.NewRepoID()
	putRawMany(t, dir, map[string][]byte{
		"meta/schema":              mustProto(t, &storagepb.SchemaVersion{Version: kvstore.SchemaVersion}),
		"repo/good":                mustProto(t, &storagepb.Repo{Name: "good", Id: string(goodID)}),
		"repoid/" + goodID.Scope(): []byte("good"),
		"repo/bad":                 {0xff, 0xff},
		kvstore.ScopePrefixForTest("mr/", goodID) + "0000000001": mrRecord(t, 1, "good"),
		kvstore.ScopePrefixForTest("mr/", badID) + "0000000001":  mrRecord(t, 1, "bad"),
	})

	s := openStore(t, dir)
	assert.Equal(t, []int64{1}, bySource(t, s, s.MergeRequests(), name(t, "good"), "feat/a"), "the readable repository is indexed")
	require.NoError(t, s.Close(ctx))
	_, ok := rawGet(t, dir, "meta/mropen")
	assert.False(t, ok, "no completion marker")
	assert.NotEmpty(t, w.attrs("index of open merge requests left incomplete"))
	bad := w.attrs("does not decode")
	require.NotEmpty(t, bad)
	assert.Equal(t, "repo/bad", bad[0]["key"])

	putRaw(t, dir, "repo/bad", mustProto(t, &storagepb.Repo{Name: "bad", Id: string(badID)}))
	putRaw(t, dir, "repoid/"+badID.Scope(), []byte("bad"))
	s = openStore(t, dir)
	assert.Equal(t, []int64{1}, bySource(t, s, s.MergeRequests(), name(t, "bad"), "feat/a"), "built again on the next open")
	require.NoError(t, s.Close(ctx))
	_, ok = rawGet(t, dir, "meta/mropen")
	assert.True(t, ok)
}

// The scans over every repository report a repo/ record that does not decode
// and skip it; a key of an ID that no repository has is skipped silently.
func TestScansReportAnUndecodableRepository(t *testing.T) {
	ctx := context.Background()
	s, mrs, n := repoWithMRs(t)
	_, err := mrs.Create(ctx, s.CI().RepoIDForTest(t, n), newMR(t, n, "kept"))
	require.NoError(t, err)
	_, err = s.Issues().Create(ctx, s.CI().RepoIDForTest(t, n), newIssue(t, n, "kept"))
	require.NoError(t, err)
	require.NoError(t, s.PendingIssues().Put(ctx, s.CI().RepoIDForTest(t, n), newPending(t, n, "kept", "", created)))
	require.NoError(t, s.PutRawForTest(ctx, kvstore.ScopePrefixForTest("mropen/", domain.NewRepoID())+"x/0000000001", []byte{1}))

	w := captureWarnings(t)
	_, err = mrs.ListOpenAll(ctx)
	require.NoError(t, err)
	assert.Empty(t, w.recs, "an unknown ID is skipped silently")

	require.NoError(t, s.PutRawForTest(ctx, "repo/broken", []byte{0xff, 0xff}))
	open, err := mrs.ListOpenAll(ctx)
	require.NoError(t, err)
	assert.Len(t, open, 1)
	issues, err := s.Issues().ListOpenAll(ctx)
	require.NoError(t, err)
	assert.Len(t, issues, 1)
	pending, err := s.PendingIssues().List(ctx, "", ports.ListPendingParams{})
	require.NoError(t, err)
	assert.Len(t, pending.Issues, 1)
	reported := w.attrs("does not decode")
	require.Len(t, reported, 3, "one per scan")
	for _, a := range reported {
		assert.Equal(t, "repo/broken", a["key"])
	}

	// The listing of one repository reads that one only.
	own, err := s.PendingIssues().List(ctx, idOf(t, s, n), ports.ListPendingParams{})
	require.NoError(t, err)
	assert.Len(t, own.Issues, 1)
	assert.Len(t, w.attrs("does not decode"), 3, "nothing more reported")
}
