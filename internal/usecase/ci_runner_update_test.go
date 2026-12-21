// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func updateRunnerCI(t *testing.T) (*usecase.CI, *mocks.CIStore) {
	t.Helper()
	store := mocks.NewCIStore(t)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)).Maybe()
	c := usecase.NewCI(t.Context(), usecase.CIConfig{Store: store, Clock: clock, Owner: "owner"})
	t.Cleanup(func() { c.Close(t.Context()) })
	return c, store
}

func priority(n int) *int { return &n }

// UpdateRunner stores the priority and answers the runner the store wrote,
// without reading it again, with the bounds of the contract inclusive.
func TestUpdateRunnerSetsThePriority(t *testing.T) {
	for _, n := range []int{domain.CIRunnerMinPriority, 0, 7, domain.CIRunnerMaxPriority} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			c, store := updateRunnerCI(t)
			runner := domain.CIRunner{ID: "r1", Name: "fast", Priority: n}
			store.EXPECT().SetRunnerPriority(mock.Anything, "r1", n).Return(runner, nil).Once()
			store.EXPECT().ListActiveJobs(mock.Anything).Return([]domain.CIJob{{RunnerID: "r1", Phase: domain.CIPhaseRunning}}, nil).Once()
			got, err := c.UpdateRunner(t.Context(), domain.Root(), "r1", ports.UpdateRunnerParams{Priority: priority(n)})
			require.NoError(t, err)
			assert.Equal(t, runner, got.CIRunner)
			assert.True(t, got.Busy)
			assert.False(t, got.Online, "never seen")
			store.AssertNotCalled(t, "GetRunner", mock.Anything, mock.Anything)
		})
	}
}

// The refusals: no field, a priority out of range, an unknown runner, and a
// caller without the rights of RemoveRunner. None of the first two reaches the
// store.
func TestUpdateRunnerRefusals(t *testing.T) {
	scoped := func(scopes []domain.Scope, repos []domain.RepoName, prefixes []string) domain.Principal {
		return domain.TokenPrincipal(domain.Token{ID: "t", Scopes: scopes, Repos: repos, BranchPrefixes: prefixes})
	}
	runnerScope := []domain.Scope{domain.ScopeRunnerRegister}
	repo, err := domain.ParseRepoName("demo")
	require.NoError(t, err)
	for name, tc := range map[string]struct {
		p      domain.Principal
		params ports.UpdateRunnerParams
		want   error
	}{
		"no field":           {domain.Root(), ports.UpdateRunnerParams{}, domain.ErrInvalid},
		"below range":        {domain.Root(), ports.UpdateRunnerParams{Priority: priority(-101)}, domain.ErrInvalid},
		"above range":        {domain.Root(), ports.UpdateRunnerParams{Priority: priority(101)}, domain.ErrInvalid},
		"anonymous":          {domain.Anonymous(), ports.UpdateRunnerParams{Priority: priority(1)}, domain.ErrUnauthenticated},
		"no runner scope":    {scoped([]domain.Scope{domain.ScopeRepoAdmin}, nil, nil), ports.UpdateRunnerParams{Priority: priority(1)}, domain.ErrForbidden},
		"repository limit":   {scoped(runnerScope, []domain.RepoName{repo}, nil), ports.UpdateRunnerParams{Priority: priority(1)}, domain.ErrForbidden},
		"branch prefix only": {scoped(runnerScope, nil, []string{"feat/"}), ports.UpdateRunnerParams{Priority: priority(1)}, domain.ErrForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := updateRunnerCI(t)
			_, err := c.UpdateRunner(t.Context(), tc.p, "r1", tc.params)
			require.ErrorIs(t, err, tc.want)
		})
	}

	t.Run("unknown runner", func(t *testing.T) {
		c, store := updateRunnerCI(t)
		store.EXPECT().SetRunnerPriority(mock.Anything, "gone", 5).Return(domain.CIRunner{}, domain.ErrNotFound).Once()
		_, err := c.UpdateRunner(t.Context(), scoped(runnerScope, nil, nil), "gone", ports.UpdateRunnerParams{Priority: priority(5)})
		require.ErrorIs(t, err, domain.ErrNotFound)
	})

	t.Run("invalid label", func(t *testing.T) {
		c, _ := updateRunnerCI(t)
		_, err := c.UpdateRunner(t.Context(), domain.Root(), "r1", ports.UpdateRunnerParams{SetLabels: true, Labels: []string{"bad label"}})
		require.ErrorIs(t, err, domain.ErrInvalid)
	})
}

func TestUpdateRunnerPauseAndLabels(t *testing.T) {
	c, store := updateRunnerCI(t)
	paused := true
	params := ports.UpdateRunnerParams{Paused: &paused, SetLabels: true, Labels: []string{"gpu"}}
	runner := domain.CIRunner{ID: "r1", Name: "fast", Paused: true, Labels: []string{"gpu", "linux", "self-hosted", "x64"}}
	store.EXPECT().UpdateRunner(mock.Anything, "r1", params).Return(runner, nil).Once()
	store.EXPECT().ListActiveJobs(mock.Anything).Return(nil, nil).Once()
	got, err := c.UpdateRunner(t.Context(), domain.Root(), "r1", params)
	require.NoError(t, err)
	assert.True(t, got.Paused)
	assert.Equal(t, runner.Labels, got.Labels)
}
