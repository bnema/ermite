// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
)

// depsStore opens a store with a repository of each name: the dependency
// records are keyed by the repository's ID, so they need one.
func depsStore(t *testing.T, names ...string) *kvstore.Deps {
	t.Helper()
	s := openStore(t, t.TempDir())
	for _, n := range names {
		rn := name(t, n)
		require.NoError(t, s.Create(t.Context(), domain.Repo{ID: depsID(rn), Name: rn, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	}
	return s.Deps()
}

// depsID is the deterministic hex ID depsStore gives the repository n.
func depsID(n domain.RepoName) domain.RepoID {
	sum := sha256.Sum256([]byte(n.String()))
	return domain.RepoID(hex.EncodeToString(sum[:16]))
}

func fullDeps(n domain.RepoName) domain.RepoDeps {
	return domain.RepoDeps{
		Repo:         n,
		CheckedAt:    created,
		SnoozedUntil: created.Add(time.Hour), Batches: []domain.DepBatch{{
			Updates: []domain.DepUpdate{
				{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Directory: "", Name: "golang.org/x/mod", Version: "v0.2.0"}, Current: "v0.1.0", Kind: domain.DepMinor, New: true},
				{DepRef: domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: ".github/workflows/ci.yml", Name: "actions/checkout", Version: "v5"}, Current: "v4", Kind: domain.DepMajor},
			},
			State: domain.DepsFailed,
			Error: "boom",
			RunID: 7,
			RunUpdates: []domain.DepUpdate{
				{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "golang.org/x/mod", Version: "v0.2.0"}, Current: "v0.1.0", Kind: domain.DepMinor},
				{DepRef: domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: ".github/workflows/ci.yml", Name: "actions/checkout", Version: "v5"}, Current: "v4", Kind: domain.DepMajor, New: true},
			},
			MR:         42,
			MRVersions: []domain.DepRef{{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.1"}}}}}
}

func TestDepsRoundTripAndAbsent(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "proj")
	n := name(t, "proj")
	got, err := d.Get(ctx, d.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.Equal(t, domain.RepoDeps{Repo: n, RepoID: depsID(n), Batches: []domain.DepBatch{{}}}, got)

	want := fullDeps(n)
	want.RepoID = depsID(n)
	_, err = d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { *r = want; return true, nil })
	require.NoError(t, err)
	got, err = d.Get(ctx, d.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestDepsAutoOpenWindowAtRoundTrip(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "window")
	n := name(t, "window")
	for _, tc := range []struct {
		name string
		at   time.Time
	}{
		{"set", created.Add(time.Minute + 123*time.Nanosecond)},
		{"zero", time.Time{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) {
				r.AutoOpenWindowAt = tc.at
				return true, nil
			})
			require.NoError(t, err)
			require.Equal(t, tc.at, got.AutoOpenWindowAt)
			got, err = d.Get(ctx, d.RepoIDForTest(t, n))
			require.NoError(t, err)
			require.Equal(t, tc.at, got.AutoOpenWindowAt)
		})
	}
}

func TestDepsQueueFieldsRoundTrip(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "queued")
	n := name(t, "queued")
	for _, tc := range []struct {
		name  string
		state domain.DepsState
	}{
		{"queued", domain.DepsQueued},
		{"drafted", domain.DepsDrafted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := domain.RepoDeps{
				Repo: n, RepoID: depsID(n), AutoOpenDisabled: true,
				SplitOut: []domain.DepName{{Ecosystem: domain.EcosystemGoMod, Name: "example.com/mod"}, {Ecosystem: domain.EcosystemNPM, Name: "@scope/pkg"}},
				Batches: []domain.DepBatch{{
					State: tc.state, Branch: "bernard/stored", Head: oid('a'), Adopted: true,
					QueuedAt: created.Add(time.Minute), Manual: true, Repro: []string{"go mod tidy", "go test ./..."},
					Drafts: []domain.DepDraft{{Sha: oid('d'), Created: true}}, Pending: oid('e'), PendingPrev: oid('a'),
				}},
			}
			got, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { *r = want; return true, nil })
			require.NoError(t, err)
			require.Equal(t, want, got)
			got, err = d.Get(ctx, d.RepoIDForTest(t, n))
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestDepsListOrder(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "zeta", "alpha", "mid")
	for _, s := range []string{"zeta", "alpha", "mid"} {
		rn := name(t, s)
		_, err := d.MutateForRepo(ctx, rn, depsID(rn), func(r *domain.RepoDeps) (bool, error) { r.Base().MR = 1; return true, nil })
		require.NoError(t, err)
	}
	list, err := d.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 3)
	require.Equal(t, "alpha", list[0].Repo.String())
	require.Equal(t, "mid", list[1].Repo.String())
	require.Equal(t, "zeta", list[2].Repo.String())
}

func TestDepsMutate(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "proj")
	n := name(t, "proj")

	got, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) {
		require.Equal(t, domain.RepoDeps{Repo: n, RepoID: depsID(n), Batches: []domain.DepBatch{{}}}, *r)
		return false, nil
	})
	require.NoError(t, err)
	require.Equal(t, domain.RepoDeps{Repo: n, RepoID: depsID(n), Batches: []domain.DepBatch{{}}}, got)
	list, err := d.List(ctx)
	require.NoError(t, err)
	require.Empty(t, list, "changed=false must not create")

	got, err = d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { r.Base().MR = 7; return true, nil })
	require.NoError(t, err)
	require.EqualValues(t, 7, got.Base().MR)
	got, err = d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { r.Base().MR = 8; return false, nil })
	require.NoError(t, err)
	require.EqualValues(t, 7, got.Base().MR)
	got, err = d.Get(ctx, d.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.EqualValues(t, 7, got.Base().MR)

	boom := errors.New("boom")
	_, err = d.MutateForRepo(ctx, n, depsID(n), func(*domain.RepoDeps) (bool, error) { return true, boom })
	require.ErrorIs(t, err, boom)
}

func TestDepsMutateInterleavedRetries(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "proj")
	n := name(t, "proj")
	calls := 0
	got, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) {
		calls++
		if calls == 1 { // a concurrent create commits after our read of the absent record
			_, err := d.MutateForRepo(ctx, n, depsID(n), func(c *domain.RepoDeps) (bool, error) { c.Base().MR = 5; return true, nil })
			require.NoError(t, err)
		}
		r.Base().RunID = 11
		return true, nil
	})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.EqualValues(t, 5, got.Base().MR, "retry saw the winner's write")
	require.EqualValues(t, 11, got.Base().RunID)
}

func TestDepsMutateConcurrent(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "proj")
	n := name(t, "proj")
	var wg sync.WaitGroup
	const workers = 4
	for range workers {
		wg.Go(func() {
			_, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { r.Base().MR++; return true, nil })
			if err != nil {
				require.ErrorIs(t, err, domain.ErrConflict)
			}
		})
	}
	wg.Wait()
	got, err := d.Get(ctx, d.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.Positive(t, got.Base().MR)
}

func TestDepsIgnore(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "proj", "other")
	n := name(t, "proj")
	other := name(t, "other")
	root := domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/a/b", Version: "v1.0.0"}
	slashDir := domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: ".github/workflows/ci.yml", Name: "actions/checkout", Version: "v5"}

	ok, err := d.IsIgnored(ctx, d.RepoIDForTest(t, n), root)
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, d.IgnoreForRepo(ctx, n, depsID(n), []domain.DepRef{root, slashDir}))
	require.NoError(t, d.IgnoreForRepo(ctx, n, depsID(n), []domain.DepRef{root}), "idempotent")
	require.NoError(t, d.IgnoreForRepo(ctx, n, depsID(n), nil))

	for _, r := range []domain.DepRef{root, slashDir} {
		ok, err = d.IsIgnored(ctx, d.RepoIDForTest(t, n), r)
		require.NoError(t, err)
		require.True(t, ok)
	}
	// Components that would collide with a naive "/"-joined key.
	for _, r := range []domain.DepRef{
		{Ecosystem: root.Ecosystem, Directory: "example.com", Name: "a/b", Version: root.Version},
		{Ecosystem: root.Ecosystem, Name: "example.com/a/b", Version: "v1.0.1"},
		{Ecosystem: root.Ecosystem, Name: "example.com/a", Version: "b@v1.0.0"},
		{Ecosystem: root.Ecosystem, Directory: "-", Name: root.Name, Version: root.Version},
		{Ecosystem: root.Ecosystem, Directory: "%", Name: root.Name, Version: root.Version},
		{Ecosystem: slashDir.Ecosystem, Directory: ".github", Name: "workflows/ci.yml/actions/checkout", Version: "v5"},
	} {
		ok, err = d.IsIgnored(ctx, d.RepoIDForTest(t, n), r)
		require.NoError(t, err)
		require.False(t, ok, "%+v", r)
	}
	ok, err = d.IsIgnored(ctx, d.RepoIDForTest(t, other), root)
	require.NoError(t, err)
	require.False(t, ok, "ignores are per repository")
}

func TestDepsFirstSeen(t *testing.T) {
	ctx := t.Context()
	d := openStore(t, t.TempDir()).Deps()
	t1, t2 := created, created.Add(time.Hour)
	got, err := d.FirstSeen(ctx, domain.EcosystemActions, "actions/checkout", "v5", "abc", t1)
	require.NoError(t, err)
	require.True(t, t1.Equal(got))
	got, err = d.FirstSeen(ctx, domain.EcosystemActions, "actions/checkout", "v5", "abc", t2)
	require.NoError(t, err)
	require.True(t, t1.Equal(got), "first time kept")
	got, err = d.FirstSeen(ctx, domain.EcosystemActions, "actions/checkout", "v5", "def", t2)
	require.NoError(t, err)
	require.True(t, t2.Equal(got), "another sha is another record")
}

func TestDepsFirstSeenRace(t *testing.T) {
	ctx := t.Context()
	d := openStore(t, t.TempDir()).Deps()
	var wg sync.WaitGroup
	res := make([]time.Time, 6)
	for i := range res {
		wg.Go(func() {
			got, err := d.FirstSeen(ctx, domain.EcosystemGoMod, "m", "v1.0.0", "", created.Add(time.Duration(i)*time.Minute))
			require.NoError(t, err)
			res[i] = got
		})
	}
	wg.Wait()
	for _, r := range res {
		require.True(t, res[0].Equal(r))
	}
}

func TestDepsDeletedWithRepository(t *testing.T) {
	ctx := t.Context()
	s := openStore(t, t.TempDir())
	d := s.Deps()
	n := name(t, "proj")
	keep := name(t, "keep")
	ref := domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}
	for _, r := range []domain.RepoName{n, keep} {
		require.NoError(t, s.Create(ctx, domain.Repo{ID: depsID(r), Name: r, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
		_, err := d.MutateForRepo(ctx, r, depsID(r), func(x *domain.RepoDeps) (bool, error) { x.Base().MR = 3; return true, nil })
		require.NoError(t, err)
		require.NoError(t, d.IgnoreForRepo(ctx, r, depsID(r), []domain.DepRef{ref}))
	}
	seen, err := d.FirstSeen(ctx, domain.EcosystemGoMod, "a/b", "v1.0.0", "", created)
	require.NoError(t, err)

	require.NoError(t, s.DeleteNamedForTest(ctx, n))

	_, err = d.Get(ctx, depsID(n))
	require.ErrorIs(t, err, domain.ErrNotFound, "the deleted ID names no record")
	_, err = d.IsIgnored(ctx, depsID(n), ref)
	require.ErrorIs(t, err, domain.ErrNotFound)
	// No record outlives the repository: a write to it is refused.
	_, err = d.MutateForRepo(ctx, n, depsID(n), func(x *domain.RepoDeps) (bool, error) { x.Base().MR = 4; return true, nil })
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.ErrorIs(t, d.IgnoreForRepo(ctx, n, depsID(n), []domain.DepRef{ref}), domain.ErrNotFound)
	list, err := d.List(ctx)
	require.NoError(t, err)
	require.Len(t, list, 1)
	require.Equal(t, keep, list[0].Repo)
	got, err := d.Get(ctx, d.RepoIDForTest(t, keep))
	require.NoError(t, err)
	require.EqualValues(t, 3, got.Base().MR)
	ok, err := d.IsIgnored(ctx, d.RepoIDForTest(t, keep), ref)
	require.NoError(t, err)
	require.True(t, ok)
	again, err := d.FirstSeen(ctx, domain.EcosystemGoMod, "a/b", "v1.0.0", "", created.Add(time.Hour))
	require.NoError(t, err)
	require.True(t, seen.Equal(again), "dseen survives repository deletion")
}

func TestDepsBatchRoundTripAndMutations(t *testing.T) {
	ctx := t.Context()
	d := depsStore(t, "batches")
	n := name(t, "batches")
	u := domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/pkg", Version: "v2.1.0"}, NewName: "example.com/pkg/v2", Current: "v1.0.0", Kind: domain.DepMajor}
	major := domain.DepBatch{Key: domain.FamilyBatchKey(u, nil), Updates: []domain.DepUpdate{u}, State: domain.DepsApplying, RunID: 12, RunUpdates: []domain.DepUpdate{u}, MR: 5, MRVersions: []domain.DepRef{u.DepRef}, MRUpdates: []domain.DepUpdate{u}, Error: "major error"}
	base := domain.DepBatch{Updates: []domain.DepUpdate{u}, State: domain.DepsFailed, Error: "base error", RunID: 4, RunUpdates: []domain.DepUpdate{u}, MR: 3, MRVersions: []domain.DepRef{u.DepRef}}
	got, err := d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { r.Batches = []domain.DepBatch{base, major}; return true, nil })
	require.NoError(t, err)
	require.Equal(t, []domain.DepBatch{base, major}, got.Batches)
	require.Equal(t, base.Updates, got.Base().Updates)
	require.Equal(t, base.MRVersions, got.Base().MRVersions)
	got, err = d.Get(ctx, d.RepoIDForTest(t, n))
	require.NoError(t, err)
	require.Equal(t, []domain.DepBatch{base, major}, got.Batches)
	// Clearing the base must not disturb a major batch.
	got, err = d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) {
		r.Base().Updates, r.Base().State, r.Base().Error, r.Base().RunID, r.Base().RunUpdates, r.Base().MR, r.Base().MRVersions = nil, domain.DepsIdle, "", 0, nil, 0, nil
		return true, nil
	})
	require.NoError(t, err)
	require.Equal(t, []domain.DepBatch{{}, major}, got.Batches)
	// A batch-aware caller can also change the base directly.
	got, err = d.MutateForRepo(ctx, n, depsID(n), func(r *domain.RepoDeps) (bool, error) { r.Batches[0] = base; return true, nil })
	require.NoError(t, err)
	require.Equal(t, []domain.DepBatch{base, major}, got.Batches)
	require.Equal(t, base.MR, got.Base().MR)
}

func TestDepsGenerateRoundTrip(t *testing.T) {
	d := depsStore(t, "proj", "other")
	repo := name(t, "proj")
	ctx := t.Context()
	gen := &domain.DependencyGenerate{Command: "make generate", Paths: []string{"**/*_templ.go", "docs/*.md"}}
	for _, setting := range []*domain.DependencyGenerate{gen, nil} {
		_, err := d.MutateForRepo(ctx, repo, depsID(repo), func(r *domain.RepoDeps) (bool, error) {
			r.Generate = setting
			return true, nil
		})
		require.NoError(t, err)
		got, err := d.Get(ctx, d.RepoIDForTest(t, repo))
		require.NoError(t, err)
		require.Equal(t, setting, got.Generate)
		list, err := d.List(ctx)
		require.NoError(t, err)
		require.Equal(t, []domain.RepoDeps{got}, list)
	}
}
