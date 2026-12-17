// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestRepoDepsToPB(t *testing.T) {
	repo, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	at := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	got := repoDepsToPB(domain.RepoDeps{
		Repo: repo, CheckedAt: at, Batches: []domain.DepBatch{{State: domain.DepsFailed, Error: "boom", MR: 7, RunID: 12,
			Updates: []domain.DepUpdate{{
				DepRef:  domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: ".github/workflows/ci.yml", Name: "actions/checkout", Version: "v5"},
				Current: "v4", Kind: domain.DepMajor, New: true,
			}}}}})
	assert.Equal(t, "app", got.Repo)
	require.Len(t, got.Batches, 1)
	base := got.Batches[0]
	assert.Empty(t, base.Key)
	assert.Equal(t, pb.RepoDependencyUpdates_STATE_FAILED, base.State)
	assert.Equal(t, "boom", base.Error)
	assert.EqualValues(t, 7, base.MergeRequestNumber)
	assert.EqualValues(t, 12, base.RunId)
	assert.True(t, got.CheckedAt.AsTime().Equal(at))
	assert.Nil(t, got.SnoozedUntil)
	require.Len(t, base.Updates, 1)
	u := base.Updates[0]
	assert.Equal(t, "github-actions", u.Ecosystem)
	assert.Equal(t, "v5", u.Latest)
	assert.Equal(t, "v4", u.Current)
	assert.Equal(t, pb.DependencyUpdate_KIND_MAJOR, u.Kind)
	assert.True(t, u.New)

	//nolint:staticcheck // checks the deprecated base fields older clients read
	{
		assert.Equal(t, pb.RepoDependencyUpdates_STATE_FAILED, got.State)
		assert.Equal(t, "boom", got.Error)
		assert.EqualValues(t, 7, got.MergeRequestNumber)
		assert.EqualValues(t, 12, got.RunId)
		assert.Equal(t, base.Updates, got.Updates)
	}

	empty := repoDepsToPB(domain.RepoDeps{})
	require.Len(t, empty.Batches, 1, "the base batch is always present")
	assert.Equal(t, pb.RepoDependencyUpdates_STATE_IDLE, empty.Batches[0].State)
	assert.Zero(t, empty.Batches[0].RunId)
	assert.Equal(t, pb.RepoDependencyUpdates_STATE_APPLYING, depsStateToPB(domain.DepsApplying))
	assert.Equal(t, pb.DependencyUpdate_KIND_PATCH, depKindToPB(domain.DepPatch))
	assert.Equal(t, pb.DependencyUpdate_KIND_MINOR, depKindToPB(domain.DepMinor))
}

func TestDepsExpectedVersionsAndErrors(t *testing.T) {
	repo, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	svc := mocks.NewDepsService(t)
	s := &depsService{svc}
	ctx := context.Background()
	want := []domain.DepRef{{Ecosystem: domain.EcosystemGoMod, Directory: "sub", Name: "x/y", Version: "v1.2.3"}}
	svc.EXPECT().Ignore(mock.Anything, mock.Anything, repo, domain.DepBatchKey("major"), want).Return(domain.RepoDeps{Repo: repo}, nil).Once()
	res, err := s.IgnoreDependencyUpdates(ctx, &pb.IgnoreDependencyUpdatesRequest{
		Repo: "app", Batch: "major", ExpectedVersions: []*pb.DependencyVersion{{Ecosystem: "gomod", Directory: "sub", Name: "x/y", Version: "v1.2.3"}},
	})
	require.NoError(t, err)
	assert.Equal(t, "app", res.Updates.Repo)

	svc.EXPECT().Open(mock.Anything, mock.Anything, repo, domain.DepBatchKey(""), []domain.DepRef{}).Return(domain.RepoDeps{}, domain.ErrPreconditionFailed).Once()
	_, err = s.OpenDependencyUpdates(ctx, &pb.OpenDependencyUpdatesRequest{Repo: "app"})
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))

	svc.EXPECT().Check(mock.Anything, mock.Anything, repo).Return(domain.RepoDeps{}, domain.ErrNotFound).Once()
	_, err = s.CheckDependencies(ctx, &pb.CheckDependenciesRequest{Repo: "app"})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "a non-owner gets not found")

	svc.EXPECT().Snooze(mock.Anything, mock.Anything, repo).Return(domain.RepoDeps{}, domain.ErrNotFound).Once()
	_, err = s.SnoozeDependencyUpdates(ctx, &pb.SnoozeDependencyUpdatesRequest{Repo: "app"})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	svc.EXPECT().List(mock.Anything, mock.Anything, domain.RepoName{}).Return(nil, domain.ErrNotFound).Once()
	_, err = s.ListDependencyUpdates(ctx, &pb.ListDependencyUpdatesRequest{})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	_, err = s.CheckDependencies(ctx, &pb.CheckDependenciesRequest{Repo: "../bad"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDepsListWithRepoFilter(t *testing.T) {
	repo, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	svc := mocks.NewDepsService(t)
	generate := &domain.DependencyGenerate{Command: "make generate", Paths: []string{"docs/*.md"}}
	svc.EXPECT().List(mock.Anything, mock.Anything, repo).Return([]domain.RepoDeps{{Repo: repo, Generate: generate, Batches: []domain.DepBatch{{State: domain.DepsQueued}, {Key: "k"}}}}, nil).Once()
	svc.EXPECT().Queue(mock.Anything, mock.Anything).Return(ports.DepsQueue{Running: 1, Limit: 2, Queued: 3}, []domain.DepsQueueEntry{{Repo: repo, Key: "x"}, {Repo: repo, Key: ""}}, nil).Once()
	r := "app"
	res, err := (&depsService{svc}).ListDependencyUpdates(context.Background(), &pb.ListDependencyUpdatesRequest{Repo: &r})
	require.NoError(t, err)
	require.Len(t, res.Repos, 1)
	assert.EqualValues(t, 1, res.GetQueue().GetRunning())
	assert.EqualValues(t, 2, res.GetQueue().GetLimit())
	assert.EqualValues(t, 3, res.GetQueue().GetQueued())
	assert.EqualValues(t, 2, res.Repos[0].Batches[0].GetQueuePosition())
	assert.Zero(t, res.Repos[0].Batches[1].GetQueuePosition())
	assert.Equal(t, generate.Command, res.Repos[0].GetGenerate().GetCommand())
	assert.Equal(t, generate.Paths, res.Repos[0].GetGenerate().GetPaths())
}

func TestRepoDepsBatchesToPB(t *testing.T) {
	up := domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/pkg", Version: "v2.1.0"}, NewName: "example.com/pkg/v2", Current: "v1.0.0", Kind: domain.DepMajor}
	for _, tc := range []struct {
		name     string
		mr       int64
		refs     []domain.DepRef
		outdated bool
	}{
		{"no MR", 0, nil, false}, {"outdated", 3, nil, true}, {"current", 3, []domain.DepRef{up.DepRef}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := domain.RepoDeps{Batches: []domain.DepBatch{{MR: 1}, {Key: domain.FamilyBatchKey(up, nil), Updates: []domain.DepUpdate{up}, State: domain.DepsFailed, Error: "failed major", RunID: 12, MR: tc.mr, MRVersions: tc.refs}}}
			got := repoDepsToPB(d)
			require.Len(t, got.Batches, 2)
			require.EqualValues(t, 1, got.Batches[0].MergeRequestNumber)
			require.Empty(t, got.Batches[0].Updates)
			batch := got.Batches[1]
			assert.Equal(t, string(d.Batches[1].Key), batch.Key)
			assert.Equal(t, tc.outdated, batch.Outdated)
			assert.Equal(t, tc.mr, batch.MergeRequestNumber)
			assert.EqualValues(t, 12, batch.RunId)
			assert.Equal(t, "failed major", batch.Error)
			assert.Equal(t, pb.RepoDependencyUpdates_STATE_FAILED, batch.State)
			require.Len(t, batch.Updates, 1)
			assert.Equal(t, up.NewName, batch.Updates[0].NewName)
		})
	}
}

func TestDepsSetAutoOpenAndSplit(t *testing.T) {
	repo, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	svc := mocks.NewDepsService(t)
	s := &depsService{svc}
	ctx := context.Background()
	svc.EXPECT().SetAutoOpen(mock.Anything, mock.Anything, repo, false).Return(domain.RepoDeps{Repo: repo, AutoOpenDisabled: true}, nil).Once()
	auto, err := s.SetDependencyAutoOpen(ctx, &pb.SetDependencyAutoOpenRequest{Repo: "app", Enabled: false})
	require.NoError(t, err)
	assert.False(t, auto.GetUpdates().GetAutoOpen())

	name := domain.DepName{Ecosystem: domain.EcosystemGoMod, Name: "x/y"}
	svc.EXPECT().Split(mock.Anything, mock.Anything, repo, name, true).Return(domain.RepoDeps{Repo: repo, SplitOut: []domain.DepName{name}}, nil).Once()
	split, err := s.SplitDependency(ctx, &pb.SplitDependencyRequest{Repo: "app", Ecosystem: "gomod", Name: "x/y", Split: true})
	require.NoError(t, err)
	require.Len(t, split.GetUpdates().GetSplitOut(), 1)
	assert.Equal(t, "x/y", split.GetUpdates().GetSplitOut()[0].GetName())

	svc.EXPECT().SetAutoOpen(mock.Anything, mock.Anything, repo, true).Return(domain.RepoDeps{}, domain.ErrNotFound).Once()
	_, err = s.SetDependencyAutoOpen(ctx, &pb.SetDependencyAutoOpenRequest{Repo: "app", Enabled: true})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))
	svc.EXPECT().Split(mock.Anything, mock.Anything, repo, name, false).Return(domain.RepoDeps{}, domain.ErrPreconditionFailed).Once()
	_, err = s.SplitDependency(ctx, &pb.SplitDependencyRequest{Repo: "app", Ecosystem: "gomod", Name: "x/y"})
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	_, err = s.SplitDependency(ctx, &pb.SplitDependencyRequest{Repo: "../bad"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
}

func TestDepsSplitValidatesTheDependency(t *testing.T) {
	s := &depsService{mocks.NewDepsService(t)} // no call expected
	for _, req := range []*pb.SplitDependencyRequest{
		{Repo: "app", Ecosystem: "", Name: "x/y", Split: true},
		{Repo: "app", Ecosystem: "cargo", Name: "x/y", Split: true},
		{Repo: "app", Ecosystem: "gomod", Name: "", Split: true},
		{Repo: "app", Ecosystem: "npm", Name: "   "},
	} {
		_, err := s.SplitDependency(context.Background(), req)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "%v", req)
	}
}

func TestDepsSetGenerate(t *testing.T) {
	repo, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	svc := mocks.NewDepsService(t)
	s := &depsService{svc}
	owner := domain.Owner()
	ctx := domain.ContextWithPrincipal(t.Context(), owner)
	for _, tc := range []struct {
		name     string
		generate *pb.DependencyGenerate
		want     domain.DependencyGenerate
		err      error
		code     connect.Code
	}{
		{name: "set", generate: &pb.DependencyGenerate{Command: "make generate", Paths: []string{"**/*_templ.go"}}, want: domain.DependencyGenerate{Command: "make generate", Paths: []string{"**/*_templ.go"}}},
		{name: "clear"},
		{name: "invalid", generate: &pb.DependencyGenerate{Command: "make generate"}, want: domain.DependencyGenerate{Command: "make generate"}, err: domain.ErrInvalid, code: connect.CodeInvalidArgument},
		{name: "missing", err: domain.ErrNotFound, code: connect.CodeNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.EXPECT().SetGenerate(mock.Anything, owner, repo, tc.want).Return(tc.err).Once()
			_, err := s.SetDependencyGenerate(ctx, &pb.SetDependencyGenerateRequest{Repo: "app", Generate: tc.generate})
			if tc.err == nil {
				require.NoError(t, err)
			} else {
				assert.Equal(t, tc.code, connect.CodeOf(err))
			}
		})
	}
	_, err = s.SetDependencyGenerate(ctx, &pb.SetDependencyGenerateRequest{Repo: "../app"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.NotContains(t, Features, "deps.generate")
}
