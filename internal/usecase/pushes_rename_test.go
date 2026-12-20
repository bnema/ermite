// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"
	"time"

	kv "bnema.dev/ermite-kv"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// simulateStoreRename renames the repository of the closed store in dir from
// → to as a rename would: only its name index changes (repo/<from> removed,
// repo/<to> written with the new name, repoid/<scope> naming it); no key of
// its data is rewritten.
func simulateStoreRename(t *testing.T, dir string, rec domain.Repo, to domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	db, err := kv.Open(ctx, dir, kv.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close(ctx)) }()
	item, ok := db.Get(ctx, []byte("repo/"+rec.Name.String()))
	require.True(t, ok)
	// The record is the one stored, with only its name changed.
	var pb storagepb.Repo
	require.NoError(t, proto.Unmarshal(item.Value, &pb))
	pb.Name = to.String()
	val, err := proto.Marshal(&pb)
	require.NoError(t, err)
	var b kv.Batch
	b.Delete([]byte("repo/" + rec.Name.String()))
	b.RequireAbsent([]byte("repo/" + to.String()))
	b.Put([]byte("repo/"+to.String()), val)
	b.Put([]byte("repoid/"+rec.ID.Scope()), []byte(to.String()))
	_, err = db.Apply(ctx, &b)
	require.NoError(t, err)
}

// A push opened under the old name, before a rename, is checked and recorded
// after it: its ref tips land in the repository of the ID it was opened on,
// and pushed_at is set on it, now under the new name.
func TestPushOpenedBeforeARenameIsRecordedAfterIt(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	old, renamed := name(t, "proj"), name(t, "proj-renamed")
	created := now.Add(-time.Hour)
	store, err := kvstore.Open(ctx, dir)
	require.NoError(t, err)
	require.NoError(t, store.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: old, Visibility: domain.VisibilityPrivate, CreatedAt: created}))
	rec, err := store.Get(ctx, old)
	require.NoError(t, err)

	open := func() (*kvstore.Store, *usecase.Pushes, *mocks.GitRepos, *mocks.EventBus, *mocks.MaintenanceScheduler) {
		git, bus, sched := mocks.NewGitRepos(t), mocks.NewEventBus(t), mocks.NewMaintenanceScheduler(t)
		clock := mocks.NewClock(t)
		clock.EXPECT().Now().Return(now).Maybe()
		repos := usecase.NewRepos(store, git, bus, clock)
		auth := usecase.NewAuth(domain.HashTokenSecret(rootSecret), mocks.NewTokenStore(t), clock)
		return store, usecase.NewPushes(store, repos, git, bus, clock, sched, auth).WithRefTips(store.CI()), git, bus, sched
	}
	_, pushes, _, _, _ := open()
	id, err := pushes.Open(ctx, domain.Root(), old, false)
	require.NoError(t, err)
	require.Equal(t, rec.ID, id)

	require.NoError(t, store.Close(ctx))
	simulateStoreRename(t, dir, rec, renamed)
	store, err = kvstore.Open(ctx, dir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	_, pushes, git, bus, sched := open()

	updates := []domain.RefUpdate{{Ref: "refs/heads/main", Old: domain.ZeroOID, New: oidA}}
	require.NoError(t, pushes.Check(ctx, domain.Root(), old, id, updates, ports.PushObjects{}), "the push opened under the old name is still accepted")
	tip, err := store.CI().GetRefTip(ctx, id, "refs/heads/main")
	require.NoError(t, err)
	assert.Equal(t, renamed, tip.Repo, "its tip is recorded in the repository of the ID")

	git.EXPECT().DefaultBranch(ctx, id).Return("main", true, nil).Once()
	sched.EXPECT().Schedule(ctx, id).Return().Once()
	bus.EXPECT().Publish(ctx, domain.PushEvent{Repo: old, RepoID: id, Updates: updates, At: now, Visibility: domain.VisibilityPrivate, CreatedAt: created}).Return().Once()
	require.NoError(t, pushes.Record(ctx, domain.Root(), old, id, updates))
	got, err := store.GetByID(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, renamed, got.Name)
	assert.True(t, got.PushedAt.Equal(now), "pushed_at is recorded on the renamed repository")
	assert.True(t, got.ActiveAt.Equal(now))
	_, err = store.Get(ctx, old)
	require.ErrorIs(t, err, domain.ErrNotFound, "the push did not recreate the old name")
}
