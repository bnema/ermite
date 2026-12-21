// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"fmt"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// trafficCapture owns copied arguments; the generated mock implements the port.
type trafficCapture struct {
	*mocks.TrafficStore
	mu      sync.Mutex
	batches [][]domain.TrafficHit
	pruned  int
}

func newTrafficCapture(t *testing.T) *trafficCapture {
	t.Helper()
	s := &trafficCapture{TrafficStore: mocks.NewTrafficStore(t)}
	s.EXPECT().Record(mock.Anything, mock.Anything).RunAndReturn(func(ctx context.Context, h []domain.TrafficHit) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.batches = append(s.batches, append([]domain.TrafficHit(nil), h...))
		return nil
	}).Maybe()
	s.EXPECT().Prune(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, time.Time) (int, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pruned++
		return 0, nil
	}).Maybe()
	return s
}
func (s *trafficCapture) snapshot() ([][]domain.TrafficHit, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]domain.TrafficHit(nil), s.batches...), s.pruned
}

func TestTrafficRecorderPrivacyAndDrops(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 1, 2, 23, 59, 0, 0, time.UTC)}
	store := newTrafficCapture(t)
	tr := usecase.NewTraffic(usecase.TrafficConfig{Store: store, Clock: clock, SelfHost: "forge.test", QueueSize: 5})
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	ip := netip.MustParseAddr("192.0.2.1")
	tr.Hit(repo, domain.TrafficView, ip, "Mozilla", "https://WWW.Example.COM/private")
	tr.Hit(repo, domain.TrafficView, ip, "GPTBot", "https://forge.test/private")
	tr.Hit(repo, domain.TrafficClone, ip, "bot", "")
	clock.t = clock.t.Add(2 * time.Minute)
	tr.Hit(repo, domain.TrafficView, ip, "", "")
	tr.Hit(repo, domain.TrafficView, ip, "curl/8", "")
	tr.Hit(repo, domain.TrafficView, ip, "Mozilla", "")
	require.Equal(t, uint64(1), tr.Dropped())
	tr.Close(t.Context())
	var hits []domain.TrafficHit
	for _, batch := range store.batches {
		hits = append(hits, batch...)
	}
	require.Len(t, hits, 5)
	require.Equal(t, hits[0].VisitorHash, hits[1].VisitorHash)
	require.Equal(t, hits[0].VisitorHash, hits[2].VisitorHash)
	require.NotEqual(t, hits[0].VisitorHash, hits[3].VisitorHash)
	require.Equal(t, hits[3].VisitorHash, hits[4].VisitorHash)
	require.Equal(t, "example.com", hits[0].ReferrerDomain)
	require.Empty(t, hits[1].ReferrerDomain)
	require.False(t, hits[0].Bot)
	require.True(t, hits[1].Bot)
	require.False(t, hits[2].Bot)
	require.True(t, hits[3].Bot)
	require.False(t, hits[4].Bot)
	tr.Hit(repo, domain.TrafficView, ip, "Mozilla", "")
	require.Equal(t, uint64(2), tr.Dropped())
	tr.Close(t.Context())
}

func TestTrafficBatchTimerPruneAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTrafficCapture(t)
		clock := &fakeClock{t: time.Now()}
		tr := usecase.NewTraffic(usecase.TrafficConfig{Store: store, Clock: clock, BatchSize: 2, FlushEvery: 5 * time.Second})
		ctx, cancel := context.WithCancel(t.Context())
		go tr.Run(ctx)
		repo, err := domain.ParseRepoName("proj")
		require.NoError(t, err)
		hit := func() { tr.Hit(repo, domain.TrafficClone, netip.MustParseAddr("192.0.2.1"), "git", "") }
		hit()
		hit()
		synctest.Wait()
		batches, _ := store.snapshot()
		require.Len(t, batches, 1)
		require.Len(t, batches[0], 2)
		hit()
		synctest.Wait()
		batches, _ = store.snapshot()
		require.Len(t, batches, 1)
		time.Sleep(5 * time.Second)
		synctest.Wait()
		batches, _ = store.snapshot()
		require.Len(t, batches, 2)
		time.Sleep(time.Hour)
		synctest.Wait()
		_, pruned := store.snapshot()
		require.Equal(t, 1, pruned)
		hit()
		synctest.Wait()
		cancel()
		synctest.Wait()
		tr.Close(t.Context())
		require.Len(t, store.batches, 3)
		require.Len(t, store.batches[2], 1)
	})
}

func TestTrafficReads(t *testing.T) {
	ctx := t.Context()
	db, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
	clock := &fakeClock{t: time.Date(2026, 6, 1, 12, 30, 0, 0, time.UTC)}
	tr := usecase.NewTraffic(usecase.TrafficConfig{Store: db.Traffic(), Clock: clock})
	a, err := domain.ParseRepoName("a")
	require.NoError(t, err)
	b, err := domain.ParseRepoName("b")
	require.NoError(t, err)
	aID := domain.NewRepoID()
	for _, r := range []domain.Repo{{ID: aID, Name: a}, {ID: domain.NewRepoID(), Name: b}} {
		require.NoError(t, db.Create(ctx, domain.Repo{ID: r.ID, Name: r.Name, CreatedAt: clock.t.Add(-90 * 24 * time.Hour), Visibility: domain.VisibilityPrivate}))
	}
	hits := []domain.TrafficHit{
		{Repo: a, Kind: domain.TrafficView, At: clock.t, ReferrerDomain: "example.test"},
		{Repo: a, Kind: domain.TrafficClone, At: clock.t},
		{Repo: a, Kind: domain.TrafficView, At: clock.t.Add(-48 * time.Hour)},
		{Repo: a, Kind: domain.TrafficView, At: clock.t, Bot: true},
		{Repo: b, Kind: domain.TrafficClone, At: clock.t.Add(-23 * time.Hour)},
		{Repo: b, Kind: domain.TrafficClone, At: clock.t.Add(-25 * time.Hour)},
	}
	require.NoError(t, db.Traffic().Record(ctx, hits))
	for _, window := range []time.Duration{24 * time.Hour, 30 * 24 * time.Hour} {
		report, err := tr.RepoTraffic(ctx, aID, window)
		require.NoError(t, err)
		size, views := 30, uint64(2)
		if window == 24*time.Hour {
			size, views = 24, 1
		}
		require.Len(t, report.Points, size)
		require.Equal(t, views, report.Totals.Views)
		require.Equal(t, uint64(1), report.Totals.Clones)
		require.Equal(t, []ports.TrafficReferrer{{Domain: "example.test", Count: 1}}, report.Referrers)
		require.Zero(t, report.Points[0].Views)
		for i := 1; i < len(report.Points); i++ {
			require.True(t, report.Points[i-1].Start.Before(report.Points[i].Start))
		}
	}
	_, err = tr.RepoTraffic(ctx, aID, time.Hour)
	require.ErrorIs(t, err, domain.ErrInvalid)
	daily, err := tr.RepoDaily(ctx, aID, 4)
	require.NoError(t, err)
	require.Equal(t, []uint64{0, 1, 0, 2}, daily)
	counts, err := tr.RepoSummary(ctx, aID)
	require.NoError(t, err)
	require.Equal(t, uint64(2), counts.Views)
	require.Equal(t, uint64(1), counts.Clones)
	require.Equal(t, uint64(1), counts.Bots)
	hourly, err := tr.RepoHourly(ctx, aID)
	require.NoError(t, err)
	require.Len(t, hourly, 24)
	require.Equal(t, clock.t.Truncate(time.Hour).Add(-23*time.Hour), hourly[0].Start)
	require.Zero(t, hourly[0].Views)
	require.Equal(t, uint64(1), hourly[23].Views)
	forge, err := tr.Forge(ctx, 24*time.Hour)
	require.NoError(t, err)
	require.Len(t, forge.Repos, 2)
	require.Equal(t, a, forge.Repos[0].Repo)
	require.Equal(t, uint64(1), forge.Totals.Views)
	require.Equal(t, uint64(2), forge.Totals.Clones)
	require.Equal(t, uint64(1), forge.Totals.Bots)
	require.Equal(t, []ports.TrafficReferrer{{Domain: "example.test", Count: 1}}, forge.Referrers)
	forge, err = tr.Forge(ctx, 30*24*time.Hour)
	require.NoError(t, err)
	require.Equal(t, uint64(2), forge.Totals.Views)
	require.Equal(t, uint64(3), forge.Totals.Clones)
	_, err = tr.RepoDaily(ctx, aID, 91)
	require.ErrorIs(t, err, domain.ErrInvalid)
	_, err = tr.Forge(ctx, 0)
	require.ErrorIs(t, err, domain.ErrInvalid)
}

func TestTrafficForgeReferrerRanking(t *testing.T) {
	ctx := t.Context()
	db, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
	clock := &fakeClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	tr := usecase.NewTraffic(usecase.TrafficConfig{Store: db.Traffic(), Clock: clock})
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	id := domain.NewRepoID()
	require.NoError(t, db.Create(ctx, domain.Repo{ID: id, Name: repo, CreatedAt: clock.t, Visibility: domain.VisibilityPrivate}))
	var hits []domain.TrafficHit
	for i := range 25 {
		hits = append(hits, domain.TrafficHit{Repo: repo, Kind: domain.TrafficView, At: clock.t, ReferrerDomain: fmt.Sprintf("site%02d.test", i)})
	}
	hits = append(hits, hits[24])
	require.NoError(t, db.Traffic().Record(ctx, hits))
	result, err := tr.Forge(ctx, 7*24*time.Hour)
	require.NoError(t, err)
	require.Len(t, result.Referrers, 20)
	require.Equal(t, ports.TrafficReferrer{Domain: "site24.test", Count: 2}, result.Referrers[0])
	require.Equal(t, "site00.test", result.Referrers[1].Domain)
	report, err := tr.RepoTraffic(ctx, id, 24*time.Hour)
	require.NoError(t, err)
	require.Len(t, report.Referrers, 10)
	require.Equal(t, result.Referrers[:10], report.Referrers)
}

func TestTrafficHitDoesNotReachRecreatedRepository(t *testing.T) {
	ctx := t.Context()
	db, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
	clock := &fakeClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	tr := usecase.NewTraffic(usecase.TrafficConfig{Store: db.Traffic(), Clock: clock})
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	oldID, newID := domain.NewRepoID(), domain.NewRepoID()
	require.NoError(t, db.Create(ctx, domain.Repo{ID: oldID, Name: repo, CreatedAt: clock.t.Add(-time.Hour), Visibility: domain.VisibilityPrivate}))
	tr.Hit(repo, domain.TrafficView, netip.MustParseAddr("192.0.2.1"), "Mozilla", "https://old.example/")
	require.NoError(t, deleteNamed(ctx, db, repo))
	require.NoError(t, db.Create(ctx, domain.Repo{ID: newID, Name: repo, CreatedAt: clock.t.Add(time.Minute), Visibility: domain.VisibilityPublic}))
	tr.Close(ctx)
	report, err := tr.RepoTraffic(ctx, newID, 24*time.Hour)
	require.NoError(t, err)
	require.Zero(t, report.Totals.Views)
	require.Empty(t, report.Referrers)
	report, err = tr.RepoTraffic(ctx, oldID, 24*time.Hour)
	require.NoError(t, err)
	require.Zero(t, report.Totals.Views, "the deleted ID reads nothing")
}

func TestTrafficVisitorNetworkIdentity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		addresses []string
		uniques   uint64
	}{
		{"same IPv6 subnet", []string{"2001:db8:1:2::1", "2001:db8:1:2:ffff::2"}, 1},
		{"different IPv6 subnets", []string{"2001:db8:1:2::1", "2001:db8:1:3::1"}, 2},
		{"different IPv4 addresses", []string{"192.0.2.1", "192.0.2.2"}, 2},
		{"mapped IPv4", []string{"192.0.2.1", "::ffff:192.0.2.1"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			clock := &fakeClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
			store := newTrafficCapture(t)
			tr := usecase.NewTraffic(usecase.TrafficConfig{Store: store, Clock: clock})
			repo, err := domain.ParseRepoName("proj")
			require.NoError(t, err)
			for _, address := range tc.addresses {
				tr.Hit(repo, domain.TrafficView, netip.MustParseAddr(address), "Mozilla", "")
			}
			tr.Close(ctx)
			var hits []domain.TrafficHit
			for _, batch := range store.batches {
				hits = append(hits, batch...)
			}
			require.Len(t, hits, 2)
			if tc.uniques == 1 {
				require.Equal(t, hits[0].VisitorHash, hits[1].VisitorHash)
			} else {
				require.NotEqual(t, hits[0].VisitorHash, hits[1].VisitorHash)
			}
			db, err := kvstore.Open(ctx, t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
			id := domain.NewRepoID()
			require.NoError(t, db.Create(ctx, domain.Repo{ID: id, Name: repo, CreatedAt: clock.t.Add(-time.Hour), Visibility: domain.VisibilityPrivate}))
			require.NoError(t, db.Traffic().Record(ctx, hits))
			reader := usecase.NewTraffic(usecase.TrafficConfig{Store: db.Traffic(), Clock: clock})
			counts, err := reader.RepoSummary(ctx, id)
			require.NoError(t, err)
			require.Equal(t, uint64(2), counts.Views)
			require.Equal(t, tc.uniques, counts.ViewUniques)
		})
	}
}

// A hit admitted under the old name and stored after a rename is counted for
// the renamed repository; one admitted for a repository deleted and created
// again under its name before the flush is not counted for the newcomer.
func TestTrafficHitFollowsTheRepositoryOfItsAdmission(t *testing.T) {
	ctx := t.Context()
	db, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close(ctx)) })
	clock := &fakeClock{t: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	tr := usecase.NewTraffic(usecase.TrafficConfig{Store: db.Traffic(), Meta: db, Clock: clock})
	old, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	renamed, err := domain.ParseRepoName("proj-renamed")
	require.NoError(t, err)
	gone, err := domain.ParseRepoName("gone")
	require.NoError(t, err)
	id, goneID, newcomer := domain.NewRepoID(), domain.NewRepoID(), domain.NewRepoID()
	require.NoError(t, db.Create(ctx, domain.Repo{ID: id, Name: old, CreatedAt: clock.t.Add(-time.Hour), Visibility: domain.VisibilityPublic}))
	require.NoError(t, db.Create(ctx, domain.Repo{ID: goneID, Name: gone, CreatedAt: clock.t.Add(-time.Hour), Visibility: domain.VisibilityPublic}))

	tr.Hit(old, domain.TrafficView, netip.MustParseAddr("192.0.2.1"), "Mozilla", "")
	tr.Hit(old, domain.TrafficClone, netip.MustParseAddr("192.0.2.2"), "git/2.50", "")
	tr.Hit(gone, domain.TrafficView, netip.MustParseAddr("192.0.2.3"), "Mozilla", "")
	_, err = db.Rename(ctx, id, old, renamed)
	require.NoError(t, err)
	require.NoError(t, deleteNamed(ctx, db, gone))
	// Created again with an older creation time: only the ID tells them apart.
	require.NoError(t, db.Create(ctx, domain.Repo{ID: newcomer, Name: gone, CreatedAt: clock.t.Add(-2 * time.Hour), Visibility: domain.VisibilityPublic}))
	tr.Close(ctx)

	report, err := tr.RepoTraffic(ctx, id, 24*time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 1, report.Totals.Views, "the view admitted under the old name")
	require.EqualValues(t, 1, report.Totals.Clones, "the clone admitted under the old name")
	report, err = tr.RepoTraffic(ctx, newcomer, 24*time.Hour)
	require.NoError(t, err)
	require.Zero(t, report.Totals.Views, "the newcomer under the name gets nothing")
}
