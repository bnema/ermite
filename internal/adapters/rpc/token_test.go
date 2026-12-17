// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"fmt"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestTokenServiceCreateToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		req      *pb.CreateTokenRequest
		usecase  error
		wantCode connect.Code
		wantCall bool
	}{
		{name: "ok", req: &pb.CreateTokenRequest{Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_READ}, Repos: []string{"demo"}}, wantCall: true},
		{name: "unspecified scope", req: &pb.CreateTokenRequest{Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_UNSPECIFIED}}, wantCode: connect.CodeInvalidArgument},
		{name: "invalid repo name", req: &pb.CreateTokenRequest{Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_READ}, Repos: []string{"../x"}}, wantCode: connect.CodeInvalidArgument},
		{name: "forbidden", req: &pb.CreateTokenRequest{Label: "ci"}, usecase: domain.ErrForbidden, wantCode: connect.CodePermissionDenied, wantCall: true},
		{name: "anonymous", req: &pb.CreateTokenRequest{Label: "ci"}, usecase: domain.ErrUnauthenticated, wantCode: connect.CodeUnauthenticated, wantCall: true},
		{name: "invalid fields", req: &pb.CreateTokenRequest{}, usecase: domain.ErrInvalid, wantCode: connect.CodeInvalidArgument, wantCall: true},
		{name: "unknown repo", req: &pb.CreateTokenRequest{Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_READ}, Repos: []string{"gone"}}, usecase: fmt.Errorf("repository gone: %w", domain.ErrNotFound), wantCode: connect.CodeNotFound, wantCall: true},
		{name: "unknown repo for a limited creator", req: &pb.CreateTokenRequest{Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_READ}, Repos: []string{"gone"}}, usecase: fmt.Errorf("%w: repository grant exceeds the creating token", domain.ErrForbidden), wantCode: connect.CodePermissionDenied, wantCall: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tokens := mocks.NewTokenService(t)
			if tt.wantCall {
				tokens.EXPECT().Create(mock.Anything, domain.Owner(), mock.Anything).
					Return(ports.CreatedToken{Token: domain.Token{ID: "t1", Label: "ci"}, Secret: "s3cret"}, tt.usecase).Once()
			}
			resp, err := (&tokenService{tokens}).CreateToken(ownerCtx(), tt.req)
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "s3cret", resp.GetSecret())
			assert.Equal(t, "t1", resp.GetToken().GetId())
		})
	}
}

func TestTokenServiceCreateTokenPassesParams(t *testing.T) {
	t.Parallel()
	tokens := mocks.NewTokenService(t)
	tokens.EXPECT().Create(mock.Anything, domain.Owner(), mock.MatchedBy(func(p ports.CreateTokenParams) bool {
		return p.Label == "ci" && len(p.Scopes) == 1 && len(p.Repos) == 1 && p.Repos[0].String() == "demo"
	})).Return(ports.CreatedToken{}, nil).Once()
	_, err := (&tokenService{tokens}).CreateToken(ownerCtx(), &pb.CreateTokenRequest{
		Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_READ}, Repos: []string{"demo"},
	})
	require.NoError(t, err)
}

func TestTokenServiceBranchPrefixes(t *testing.T) {
	t.Parallel()
	tokens := mocks.NewTokenService(t)
	tokens.EXPECT().Create(mock.Anything, domain.Owner(), mock.MatchedBy(func(p ports.CreateTokenParams) bool {
		return assert.ObjectsAreEqual([]string{"agent/claude/", "bot/"}, p.BranchPrefixes)
	})).Return(ports.CreatedToken{
		Token:  domain.Token{ID: "t1", BranchPrefixes: []string{"agent/claude/", "bot/"}},
		Secret: "s",
	}, nil).Once()
	resp, err := (&tokenService{tokens}).CreateToken(ownerCtx(), &pb.CreateTokenRequest{
		Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_WRITE}, BranchPrefixes: []string{"agent/claude/", "bot/"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"agent/claude/", "bot/"}, resp.GetToken().GetBranchPrefixes())

	// A malformed prefix is the use case's invalid_token: invalid_argument.
	tokens.EXPECT().Create(mock.Anything, domain.Owner(), mock.Anything).Return(ports.CreatedToken{}, domain.ErrInvalidToken).Once()
	_, err = (&tokenService{tokens}).CreateToken(ownerCtx(), &pb.CreateTokenRequest{
		Label: "ci", Scopes: []pb.Scope{pb.Scope_SCOPE_REPO_WRITE}, BranchPrefixes: []string{"agent"},
	})
	requireCode(t, connect.CodeInvalidArgument, err)

	// Listing returns them too; a token without any has none.
	tokens.EXPECT().ListPage(mock.Anything, domain.Owner(), 0, "").
		Return(ports.TokenPage{Tokens: []domain.Token{{ID: "a", BranchPrefixes: []string{"x/"}}, {ID: "b"}}}, nil).Once()
	list, err := (&tokenService{tokens}).ListTokens(ownerCtx(), &pb.ListTokensRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"x/"}, list.GetTokens()[0].GetBranchPrefixes())
	assert.Empty(t, list.GetTokens()[1].GetBranchPrefixes())
}

func TestTokenServiceRevokeToken(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		usecase  error
		wantCode connect.Code
	}{
		{name: "ok"},
		{name: "not found", usecase: domain.ErrNotFound, wantCode: connect.CodeNotFound},
		{name: "forbidden", usecase: domain.ErrForbidden, wantCode: connect.CodePermissionDenied},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tokens := mocks.NewTokenService(t)
			tokens.EXPECT().Revoke(mock.Anything, domain.Owner(), "t1").Return(tt.usecase).Once()
			_, err := (&tokenService{tokens}).RevokeToken(ownerCtx(), &pb.RevokeTokenRequest{Id: "t1"})
			if tt.wantCode != 0 {
				requireCode(t, tt.wantCode, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestTokenServiceListTokens(t *testing.T) {
	t.Parallel()
	tokens := mocks.NewTokenService(t)
	tokens.EXPECT().ListPage(mock.Anything, domain.Owner(), 5, "tok").
		Return(ports.TokenPage{Tokens: []domain.Token{{ID: "a"}, {ID: "b"}}, NextPageToken: "n"}, nil).Once()
	resp, err := (&tokenService{tokens}).ListTokens(ownerCtx(), &pb.ListTokensRequest{PageSize: 5, PageToken: "tok"})
	require.NoError(t, err)
	assert.Len(t, resp.GetTokens(), 2)
	assert.Equal(t, "n", resp.GetNextPageToken())

	tokens.EXPECT().ListPage(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ports.TokenPage{}, domain.ErrInvalidPageToken).Once()
	_, err = (&tokenService{tokens}).ListTokens(ownerCtx(), &pb.ListTokensRequest{})
	requireCode(t, connect.CodeInvalidArgument, err)
}

func TestTokenToPBReposRestricted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		tok            domain.Token
		wantRestricted bool
		wantRepos      []string
	}{
		{name: "unrestricted", tok: domain.Token{ID: "a"}},
		{name: "live repos", tok: domain.Token{ID: "b", ReposRestricted: true, RepoIDs: []domain.RepoID{"r1"}, Repos: []domain.RepoName{mustRepoName(t, "demo")}}, wantRestricted: true, wantRepos: []string{"demo"}},
		{name: "every repo deleted", tok: domain.Token{ID: "c", ReposRestricted: true, RepoIDs: []domain.RepoID{"gone"}}, wantRestricted: true},
		{name: "empty grant", tok: domain.Token{ID: "d", ReposRestricted: true}, wantRestricted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := tokenToPB(tt.tok)
			assert.Equal(t, tt.wantRestricted, got.GetReposRestricted())
			assert.Equal(t, tt.wantRepos, got.GetRepos())
		})
	}
}

func TestTokenServiceListTokensReposRestricted(t *testing.T) {
	t.Parallel()
	tokens := mocks.NewTokenService(t)
	tokens.EXPECT().ListPage(mock.Anything, domain.Owner(), 0, "").
		Return(ports.TokenPage{Tokens: []domain.Token{{ID: "dead", ReposRestricted: true, RepoIDs: []domain.RepoID{"gone"}}, {ID: "all"}}}, nil).Once()
	resp, err := (&tokenService{tokens}).ListTokens(ownerCtx(), &pb.ListTokensRequest{})
	require.NoError(t, err)
	require.Len(t, resp.GetTokens(), 2)
	assert.True(t, resp.GetTokens()[0].GetReposRestricted())
	assert.Empty(t, resp.GetTokens()[0].GetRepos())
	assert.False(t, resp.GetTokens()[1].GetReposRestricted())
	assert.Contains(t, Features, "repos.id")
}
