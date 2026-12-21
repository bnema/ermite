// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// ownerCtx is the context of a call made by the owner, as the interceptor
// leaves it.
func ownerCtx() context.Context {
	return domain.ContextWithPrincipal(context.Background(), domain.Owner())
}

func mustRepoName(t *testing.T, s string) domain.RepoName {
	t.Helper()
	n, err := domain.ParseRepoName(s)
	require.NoError(t, err)
	return n
}

func requireCode(t *testing.T, want connect.Code, err error) {
	t.Helper()
	require.Error(t, err)
	assert.Equal(t, want, connect.CodeOf(err), err.Error())
}

func TestRepoServiceGetRepo(t *testing.T) {
	t.Parallel()
	boom := errors.New("disk on fire")
	tests := []struct {
		name     string
		repo     string
		usecase  error
		viewErr  error
		wantCode connect.Code
		wantCall bool
	}{
		{name: "ok", repo: "demo", wantCall: true},
		{name: "invalid name never reaches the use case", repo: "../etc", wantCode: connect.CodeInvalidArgument},
		{name: "not found", repo: "demo", usecase: domain.ErrNotFound, wantCode: connect.CodeNotFound, wantCall: true},
		{name: "forbidden", repo: "demo", usecase: domain.ErrForbidden, wantCode: connect.CodePermissionDenied, wantCall: true},
		{name: "unauthenticated", repo: "demo", usecase: domain.ErrUnauthenticated, wantCode: connect.CodeUnauthenticated, wantCall: true},
		{name: "unknown error is internal and opaque", repo: "demo", usecase: boom, wantCode: connect.CodeInternal, wantCall: true},
		{name: "view failure", repo: "demo", viewErr: domain.ErrNotFound, wantCode: connect.CodeNotFound, wantCall: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repos := mocks.NewRepoService(t)
			if tt.wantCall {
				repo := domain.Repo{Name: mustRepoName(t, "demo"), Description: "d", Visibility: domain.VisibilityPublic}
				repos.EXPECT().Get(mock.Anything, domain.Owner(), repo.Name).Return(repo, tt.usecase).Once()
				if tt.usecase == nil {
					repos.EXPECT().View(mock.Anything, repo).Return(ports.RepoView{Repo: repo, DefaultBranch: "main"}, tt.viewErr).Once()
				}
			}
			svc := &repoService{repos: repos}
			resp, err := svc.GetRepo(ownerCtx(), &pb.GetRepoRequest{Repo: tt.repo})
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				if errors.Is(tt.usecase, boom) {
					assert.NotContains(t, err.Error(), "disk on fire")
				}
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "demo", resp.GetRepo().GetName())
			assert.Equal(t, "main", resp.GetRepo().GetDefaultBranch())
		})
	}
}

func TestRepoServiceCreateRepo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		req      *pb.CreateRepoRequest
		usecase  error
		wantCode connect.Code
		wantCall bool
	}{
		{name: "ok", req: &pb.CreateRepoRequest{Name: "demo", Topics: []string{"go", "cli"}, Visibility: pb.Visibility_VISIBILITY_PRIVATE}, wantCall: true},
		{name: "invalid name", req: &pb.CreateRepoRequest{Name: "Bad Name", Visibility: pb.Visibility_VISIBILITY_PRIVATE}, wantCode: connect.CodeInvalidArgument},
		{name: "unknown visibility", req: &pb.CreateRepoRequest{Name: "demo", Visibility: pb.Visibility(99)}, wantCode: connect.CodeInvalidArgument},
		{name: "already exists", req: &pb.CreateRepoRequest{Name: "demo"}, usecase: domain.ErrAlreadyExists, wantCode: connect.CodeAlreadyExists, wantCall: true},
		{name: "forbidden", req: &pb.CreateRepoRequest{Name: "demo"}, usecase: domain.ErrForbidden, wantCode: connect.CodePermissionDenied, wantCall: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repos := mocks.NewRepoService(t)
			if tt.wantCall {
				repo := domain.Repo{Name: mustRepoName(t, "demo"), Visibility: domain.VisibilityPrivate}
				repos.EXPECT().Create(mock.Anything, domain.Owner(), mock.MatchedBy(func(p ports.CreateRepoParams) bool {
					return p.Name.String() == "demo" && slices.Equal(p.Topics, tt.req.GetTopics())
				})).Return(repo, tt.usecase).Once()
				if tt.usecase == nil {
					repos.EXPECT().View(mock.Anything, repo).Return(ports.RepoView{Repo: repo}, nil).Once()
				}
			}
			resp, err := (&repoService{repos: repos}).CreateRepo(ownerCtx(), tt.req)
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "demo", resp.GetRepo().GetName())
			assert.Equal(t, pb.Visibility_VISIBILITY_PRIVATE, resp.GetRepo().GetVisibility())
		})
	}
}

func TestRepoServiceUpdateRepoValidatesMask(t *testing.T) {
	t.Parallel()
	assert.Contains(t, Features, "repo.rename")
	tests := []struct {
		name     string
		req      *pb.UpdateRepoRequest
		usecase  error
		wantCode connect.Code
		wantCall bool
	}{
		{name: "empty mask", req: &pb.UpdateRepoRequest{Repo: "demo"}, wantCode: connect.CodeInvalidArgument},
		{name: "rename alone", req: &pb.UpdateRepoRequest{Repo: "demo", NewName: new("other")}, wantCall: true},
		{name: "empty new name", req: &pb.UpdateRepoRequest{Repo: "demo", NewName: new("")}, wantCode: connect.CodeInvalidArgument},
		{
			name:     "rename with other fields",
			req:      &pb.UpdateRepoRequest{Repo: "demo", NewName: new("other"), UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}, Description: "new"},
			wantCall: true,
		},
		{
			name:     "unknown path",
			req:      &pb.UpdateRepoRequest{Repo: "demo", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"name"}}},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:     "unspecified visibility",
			req:      &pb.UpdateRepoRequest{Repo: "demo", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"visibility"}}},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:     "invalid repo name",
			req:      &pb.UpdateRepoRequest{Repo: "", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}},
			wantCode: connect.CodeInvalidArgument,
		},
		{
			name:     "not found",
			req:      &pb.UpdateRepoRequest{Repo: "demo", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}},
			usecase:  domain.ErrNotFound,
			wantCode: connect.CodeNotFound, wantCall: true,
		},
		{
			name:     "precondition failed",
			req:      &pb.UpdateRepoRequest{Repo: "demo", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"default_branch"}}, DefaultBranch: "nope"},
			usecase:  domain.ErrPreconditionFailed,
			wantCode: connect.CodeFailedPrecondition, wantCall: true,
		},
		{
			name:     "ok",
			req:      &pb.UpdateRepoRequest{Repo: "demo", UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}, Description: "new"},
			wantCall: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repos := mocks.NewRepoService(t)
			if tt.wantCall {
				repo := domain.Repo{Name: mustRepoName(t, "demo"), Description: "new"}
				repos.EXPECT().Update(mock.Anything, domain.Owner(), repo.Name, mock.Anything).Return(repo, tt.usecase).Once()
				if tt.usecase == nil {
					repos.EXPECT().View(mock.Anything, repo).Return(ports.RepoView{Repo: repo}, nil).Once()
				}
			}
			resp, err := (&repoService{repos: repos}).UpdateRepo(ownerCtx(), tt.req)
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "new", resp.GetRepo().GetDescription())
		})
	}
}

func TestRepoServiceDeleteRepo(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		repo     string
		usecase  error
		wantCode connect.Code
		wantCall bool
	}{
		{name: "ok", repo: "demo", wantCall: true},
		{name: "invalid name", repo: "a/../b", wantCode: connect.CodeInvalidArgument},
		{name: "not found", repo: "demo", usecase: domain.ErrNotFound, wantCode: connect.CodeNotFound, wantCall: true},
		{name: "forbidden", repo: "demo", usecase: domain.ErrForbidden, wantCode: connect.CodePermissionDenied, wantCall: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			repos := mocks.NewRepoService(t)
			if tt.wantCall {
				repos.EXPECT().Delete(mock.Anything, domain.Owner(), mustRepoName(t, tt.repo)).Return(tt.usecase).Once()
			}
			_, err := (&repoService{repos: repos}).DeleteRepo(ownerCtx(), &pb.DeleteRepoRequest{Repo: tt.repo})
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRepoServiceListRepos(t *testing.T) {
	t.Parallel()
	t.Run("pages and views every repo", func(t *testing.T) {
		t.Parallel()
		repos := mocks.NewRepoService(t)
		a := domain.Repo{Name: mustRepoName(t, "a")}
		b := domain.Repo{Name: mustRepoName(t, "b")}
		repos.EXPECT().ListPage(mock.Anything, domain.Owner(), 2, "tok").Return(ports.RepoPage{Repos: []domain.Repo{a, b}, NextPageToken: "next"}, nil).Once()
		repos.EXPECT().View(mock.Anything, a).Return(ports.RepoView{Repo: a}, nil).Once()
		repos.EXPECT().View(mock.Anything, b).Return(ports.RepoView{Repo: b}, nil).Once()
		resp, err := (&repoService{repos: repos}).ListRepos(ownerCtx(), &pb.ListReposRequest{PageSize: 2, PageToken: "tok"})
		require.NoError(t, err)
		require.Len(t, resp.GetRepos(), 2)
		assert.Equal(t, "next", resp.GetNextPageToken())
	})
	for name, tc := range map[string]struct {
		err  error
		code connect.Code
	}{
		"bad page token":  {domain.ErrInvalidPageToken, connect.CodeInvalidArgument},
		"bad page size":   {domain.ErrInvalidPageSize, connect.CodeInvalidArgument},
		"unauthenticated": {domain.ErrUnauthenticated, connect.CodeUnauthenticated},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repos := mocks.NewRepoService(t)
			repos.EXPECT().ListPage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ports.RepoPage{}, tc.err).Once()
			_, err := (&repoService{repos: repos}).ListRepos(ownerCtx(), &pb.ListReposRequest{})
			requireCode(t, tc.code, err)
		})
	}
}

func TestUpdateParamsTopics(t *testing.T) {
	t.Parallel()
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }

	params, err := updateParams(&pb.UpdateRepoRequest{UpdateMask: mask("topics"), Topics: []string{"go", "cli"}})
	require.NoError(t, err)
	require.NotNil(t, params.Topics)
	assert.Equal(t, []string{"go", "cli"}, *params.Topics)
	assert.Nil(t, params.Description, "only the masked fields are set")

	params, err = updateParams(&pb.UpdateRepoRequest{UpdateMask: mask("topics")})
	require.NoError(t, err)
	require.NotNil(t, params.Topics, "a masked empty list is a clear, not an absent field")
	assert.Empty(t, *params.Topics)

	params, err = updateParams(&pb.UpdateRepoRequest{UpdateMask: mask("description"), Topics: []string{"go"}})
	require.NoError(t, err)
	assert.Nil(t, params.Topics, "topics outside the mask are ignored")
}

func TestRepoToPBTopics(t *testing.T) {
	t.Parallel()
	got := repoToPB(ports.RepoView{Repo: domain.Repo{Name: mustRepoName(t, "demo"), Topics: []string{"cli", "go"}}})
	assert.Equal(t, []string{"cli", "go"}, got.GetTopics())
	assert.Empty(t, repoToPB(ports.RepoView{Repo: domain.Repo{Name: mustRepoName(t, "demo")}}).GetTopics())
}

func TestUpdateParamsAllowAutoMerge(t *testing.T) {
	t.Parallel()
	mask := func(paths ...string) *fieldmaskpb.FieldMask { return &fieldmaskpb.FieldMask{Paths: paths} }
	settings := &pb.RepoSettings{AllowAutoMerge: true, AllowedMergeModes: []pb.MergeMode{pb.MergeMode_MERGE_MODE_SQUASH}}

	params, err := updateParams(&pb.UpdateRepoRequest{UpdateMask: mask("settings.allow_auto_merge"), Settings: settings})
	require.NoError(t, err)
	require.NotNil(t, params.AllowAutoMerge)
	assert.True(t, *params.AllowAutoMerge)
	assert.Nil(t, params.AllowedMergeModes)

	params, err = updateParams(&pb.UpdateRepoRequest{UpdateMask: mask("settings"), Settings: settings})
	require.NoError(t, err)
	require.NotNil(t, params.AllowAutoMerge, "settings covers allow_auto_merge")
	assert.True(t, *params.AllowAutoMerge)
	require.NotNil(t, params.AllowedMergeModes)

}

func TestArchivedMapping(t *testing.T) {
	for _, archived := range []bool{false, true} {
		params, err := updateParams(&pb.UpdateRepoRequest{Archived: new(archived), UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"archived"}}})
		require.NoError(t, err)
		require.NotNil(t, params.Archived)
		assert.Equal(t, archived, *params.Archived)
		got := repoToPB(ports.RepoView{Repo: domain.Repo{Name: mustRepoName(t, "demo"), Archived: archived}})
		assert.Equal(t, archived, got.GetArchived())
	}
	params, err := updateParams(&pb.UpdateRepoRequest{Archived: new(true), UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	require.NoError(t, err)
	assert.Nil(t, params.Archived)
	params, err = updateParams(&pb.UpdateRepoRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"archived"}}})
	require.NoError(t, err)
	require.NotNil(t, params.Archived)
	assert.False(t, *params.Archived)
	assert.Contains(t, Features, "repos.archived")
}

func TestUpdateParamsCIAutoCancel(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		params, err := updateParams(&pb.UpdateRepoRequest{CiAutoCancel: &enabled})
		require.NoError(t, err)
		require.NotNil(t, params.CIAutoCancel)
		assert.Equal(t, enabled, *params.CIAutoCancel)
	}
}

func TestRepoToPBLanguages(t *testing.T) {
	t.Parallel()
	got := repoToPB(ports.RepoView{
		Repo:      domain.Repo{Name: mustRepoName(t, "demo")},
		Languages: []domain.LanguageShare{{Name: "Go", Bytes: 3, Percent: 75}, {Name: "C++", Bytes: 1, Percent: 25}},
	})
	require.Len(t, got.GetLanguages(), 2)
	assert.Equal(t, "Go", got.GetLanguages()[0].GetName())
	assert.Equal(t, int64(3), got.GetLanguages()[0].GetBytes())
	assert.InDelta(t, 25, got.GetLanguages()[1].GetPercent(), 1e-9)
	assert.Empty(t, repoToPB(ports.RepoView{Repo: domain.Repo{Name: mustRepoName(t, "demo")}}).GetLanguages())
	assert.Contains(t, Features, "repos.languages")
}

func TestRepoToPBID(t *testing.T) {
	t.Parallel()
	got := repoToPB(ports.RepoView{Repo: domain.Repo{ID: "0123abcd", Name: mustRepoName(t, "demo")}})
	assert.Equal(t, "0123abcd", got.GetId())
}

func TestRepoTrafficRanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		r      pb.TrafficRange
		window time.Duration
	}{
		{"unspecified", pb.TrafficRange_TRAFFIC_RANGE_UNSPECIFIED, 30 * 24 * time.Hour},
		{"30d", pb.TrafficRange_TRAFFIC_RANGE_30D, 30 * 24 * time.Hour},
		{"24h", pb.TrafficRange_TRAFFIC_RANGE_24H, 24 * time.Hour},
		{"unknown", pb.TrafficRange(99), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := mocks.NewRepoService(t)
			repos.EXPECT().Get(mock.Anything, domain.Owner(), mustRepoName(t, "demo")).Return(domain.Repo{ID: "id-demo"}, nil).Once()
			traffic := mocks.NewTrafficReportReader(t)
			if tc.window > 0 {
				traffic.EXPECT().RepoTraffic(mock.Anything, domain.RepoID("id-demo"), tc.window).Return(ports.TrafficReport{}, nil).Once()
			}
			out, err := (&repoService{repos: repos, traffic: traffic}).GetRepoTraffic(ownerCtx(), &pb.GetRepoTrafficRequest{Repo: "demo", Range: tc.r})
			if tc.window == 0 {
				requireCode(t, connect.CodeInvalidArgument, err)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out.GetTotals())
			require.Empty(t, out.GetPoints())
			require.Empty(t, out.GetReferrers())
		})
	}
}

func TestRepoTrafficMapsReport(t *testing.T) {
	demo := mustRepoName(t, "demo")
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	report := ports.TrafficReport{
		Totals:    domain.TrafficCounts{Views: 9, ViewUniques: 4, Clones: 3, CloneUniques: 2, Bots: 7, Partial: true},
		Points:    []domain.TrafficBucket{{Start: start, TrafficCounts: domain.TrafficCounts{Views: 9, ViewUniques: 4}}, {Start: start.Add(24 * time.Hour)}},
		Referrers: []ports.TrafficReferrer{{Domain: "example.com", Count: 5}},
	}
	repos := mocks.NewRepoService(t)
	repos.EXPECT().Get(mock.Anything, domain.Owner(), demo).Return(domain.Repo{ID: "id-demo"}, nil).Once()
	traffic := mocks.NewTrafficReportReader(t)
	traffic.EXPECT().RepoTraffic(mock.Anything, domain.RepoID("id-demo"), 30*24*time.Hour).Return(report, nil).Once()
	out, err := (&repoService{repos: repos, traffic: traffic}).GetRepoTraffic(ownerCtx(), &pb.GetRepoTrafficRequest{Repo: "demo"})
	require.NoError(t, err)
	totals := out.GetTotals()
	assert.Equal(t, []uint64{9, 4, 3, 2}, []uint64{totals.GetViews(), totals.GetViewUniques(), totals.GetClones(), totals.GetCloneUniques()})
	assert.True(t, totals.GetPartial())
	require.Len(t, out.GetPoints(), 2)
	assert.True(t, out.GetPoints()[0].GetStart().AsTime().Equal(start))
	assert.Equal(t, uint64(9), out.GetPoints()[0].GetCounts().GetViews())
	assert.Equal(t, uint64(4), out.GetPoints()[0].GetCounts().GetViewUniques())
	assert.True(t, out.GetPoints()[1].GetStart().AsTime().Equal(start.Add(24*time.Hour)))
	require.Len(t, out.GetReferrers(), 1)
	assert.Equal(t, "example.com", out.GetReferrers()[0].GetDomain())
	assert.Equal(t, uint64(5), out.GetReferrers()[0].GetCount())
}

func TestRepoTrafficPropagatesErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		code connect.Code
	}{
		{"invalid", domain.ErrInvalid, connect.CodeInvalidArgument},
		{"internal", errors.New("disk failed"), connect.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			demo := mustRepoName(t, "demo")
			repos := mocks.NewRepoService(t)
			repos.EXPECT().Get(mock.Anything, domain.Owner(), demo).Return(domain.Repo{ID: "id-demo"}, nil).Once()
			traffic := mocks.NewTrafficReportReader(t)
			traffic.EXPECT().RepoTraffic(mock.Anything, domain.RepoID("id-demo"), 24*time.Hour).Return(ports.TrafficReport{}, tc.err).Once()
			_, err := (&repoService{repos: repos, traffic: traffic}).GetRepoTraffic(ownerCtx(), &pb.GetRepoTrafficRequest{Repo: "demo", Range: pb.TrafficRange_TRAFFIC_RANGE_24H})
			requireCode(t, tc.code, err)
		})
	}
}

func TestRepoTrafficAccessAndUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   string
		access error
		code   connect.Code
	}{
		{"invalid", "../etc", nil, connect.CodeInvalidArgument},
		{"private hidden", "demo", domain.ErrNotFound, connect.CodeNotFound},
		{"public unavailable", "demo", nil, connect.CodeUnimplemented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repos := mocks.NewRepoService(t)
			if tc.repo == "demo" {
				repos.EXPECT().Get(mock.Anything, domain.Anonymous(), mustRepoName(t, "demo")).Return(domain.Repo{}, tc.access).Once()
			}
			svc := &repoService{repos: repos}
			if tc.code != connect.CodeUnimplemented {
				// No expectation: a hidden or invalid repository never reaches the traffic port.
				svc.traffic = mocks.NewTrafficReportReader(t)
			}
			_, err := svc.GetRepoTraffic(context.Background(), &pb.GetRepoTrafficRequest{Repo: tc.repo})
			requireCode(t, tc.code, err)
		})
	}
}
