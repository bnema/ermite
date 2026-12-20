// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// replaceAfterRead makes the n-th repository read of f return the
// repository, then replaces it under its name before anything is written.
func (f *mirrorFixture) replaceAfterRead(n int32) {
	var reads atomic.Int32
	f.afterGet = func() {
		if reads.Add(1) == n {
			f.replaceRepo(f.repo)
		}
	}
}

// The configuration writes of a repository replaced under its name after
// they were authorized do not land on the replacement: the store refuses the
// ID the authorization read (domain.ErrNotFound) and the replacement keeps
// its config and status.
func TestMirrorsConfigWritesRefuseARepositoryReplacedAfterAuthorization(t *testing.T) {
	kept := domain.MirrorRepoConfig{URL: "git@example.com:acme/kept", UpdatedAt: now}
	for _, tc := range []struct {
		name  string
		write func(*mirrorFixture) error
	}{
		{"SetRepoMirror", func(f *mirrorFixture) error {
			_, err := f.m.SetRepoMirror(context.Background(), domain.Root(), domain.MirrorRepoConfig{Repo: f.repo, URL: "git@example.com:acme/old"})
			return err
		}},
		{"SetRepoExcluded", func(f *mirrorFixture) error {
			_, err := f.m.SetRepoExcluded(context.Background(), domain.Root(), f.repo, true)
			return err
		}},
		{"RemoveRepoMirror", func(f *mirrorFixture) error {
			return f.m.RemoveRepoMirror(context.Background(), domain.Root(), f.repo)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMirrorFixture(t)
			c := kept
			c.Repo = f.repo
			f.setRepoConfig(c)
			before := f.statusOf(f.repo)
			f.replaceAfterRead(1) // the authorization
			require.ErrorIs(t, tc.write(f), domain.ErrNotFound)
			f.mu.Lock()
			got := f.cfgs[f.repo]
			f.mu.Unlock()
			assert.Equal(t, c, got, "the replacement's config is untouched")
			assert.Equal(t, before, f.statusOf(f.repo), "the replacement's status is untouched")
		})
	}
}

// A sync whose repository is replaced under its name during the push records
// neither its snapshot nor its status on the replacement.
func TestMirrorsSyncDoesNotRecordOnARepositoryReplacedDuringThePush(t *testing.T) {
	f := newMirrorFixture(t)
	before := f.statusOf(f.repo)
	f.push.EXPECT().Push(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, ports.MirrorPush) (ports.MirrorPushResult, error) {
		f.replaceRepo(f.repo)
		return ports.MirrorPushResult{}, nil
	}).Once()
	_, err := f.m.Sync(context.Background(), domain.Root(), f.repo, true)
	require.ErrorIs(t, err, domain.ErrNotFound)
	_, ok := f.snapshotOf(f.repo)
	assert.False(t, ok, "no snapshot recorded for the replacement")
	assert.Equal(t, before, f.statusOf(f.repo))
}

// A sync whose repository is replaced after the job read it does not touch
// the replacement's mirror: the job reads the config and status of the ID it
// was queued for (GetByID), which no repository has any more, so it finds no
// config, reports the mirror disabled and writes no status (no PutStatus).
func TestMirrorsDisabledSyncDoesNotWriteAReplacement(t *testing.T) {
	f := newMirrorFixture(t)
	f.setGlobal(domain.MirrorGlobalConfig{})
	before := f.statusOf(f.repo)
	require.NotEqual(t, domain.MirrorDisabled, before.State)
	f.replaceAfterRead(2) // the authorization of Sync, then the read of its job
	res, err := f.m.Sync(context.Background(), domain.Root(), f.repo, true)
	require.NoError(t, err)
	assert.Equal(t, domain.MirrorDisabled, res.Status.State)
	assert.Equal(t, before, f.statusOf(f.repo))
	assert.Zero(t, f.statusWrites())
}

// The sync state in memory is keyed by repository ID: a repository deleted
// and created again under the name of one whose last sync was clean is not
// taken for clean.
func TestMirrorsStateIsKeyedByRepositoryID(t *testing.T) {
	f := newMirrorFixture(t)
	pushes := f.pushes(t, nil)
	_, err := f.m.Sync(context.Background(), domain.Root(), f.repo, true)
	require.NoError(t, err)
	require.Equal(t, 1, *pushes)

	f.replaceRepo(f.repo) // same name, new ID: no generation, no snapshot
	f.advance(5 * time.Minute)
	f.m.ScheduleNow(context.Background())
	f.drain(t)
	assert.Equal(t, 2, f.refReads(), "the replacement is not taken for clean: it syncs")
}

// A global policy change resets the status of each repository it listed;
// one replaced under its name since the listing keeps its own status, and
// the saved policy is not reported as failed for it.
func TestMirrorsGlobalResetDoesNotWriteARepositoryReplacedAfterTheListing(t *testing.T) {
	f := newMirrorFixture(t)
	other := name(t, "other")
	f.addRepo(other)
	paused := domain.MirrorStatus{Repo: f.repo, State: domain.MirrorPaused, Class: domain.MirrorClassDiverged}
	f.setStatus(paused)
	f.setStatus(domain.MirrorStatus{Repo: other, State: domain.MirrorPaused, Class: domain.MirrorClassDiverged})
	f.afterList = func() { f.replaceRepo(f.repo) }
	g, err := f.m.SetGlobalConfig(context.Background(), domain.Root(), ports.MirrorGlobalPatch{Cron: ptr("*/10 * * * *")})
	require.NoError(t, err)
	assert.Equal(t, "*/10 * * * *", g.Cron)
	assert.Equal(t, paused, f.statusOf(f.repo), "the replacement keeps its status")
	assert.Equal(t, domain.MirrorOK, f.statusOf(other).State, "the other repository is reset")
}
