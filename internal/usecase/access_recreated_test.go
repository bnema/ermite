// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// A repository deleted and created again under the same name gets a new ID: a
// token limited to the old repository reaches nothing in the new one, though
// it lists the same name.
func TestLimitedTokenDeniedOnRecreatedRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	at := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	n, err := domain.ParseRepoName("app")
	require.NoError(t, err)
	oldID, newID := domain.NewRepoID(), domain.NewRepoID()
	require.NotEqual(t, oldID, newID)
	oldRepo := domain.Repo{ID: oldID, Name: n, Visibility: domain.VisibilityPrivate}
	newRepo := domain.Repo{ID: newID, Name: n, Visibility: domain.VisibilityPrivate}
	tok := domain.Token{
		ID:     "limited",
		Scopes: []domain.Scope{domain.ScopeRepoWrite, domain.ScopeMRMerge, domain.ScopeJournalRead},
		Repos:  []domain.RepoName{n}, RepoIDs: []domain.RepoID{oldID},
		ReposRestricted: true,
	}
	p := domain.TokenPrincipal(tok)

	// The token reaches the repository it was bound to.
	require.True(t, canWrite(p, oldRepo))
	require.NoError(t, scopeAccess(p, oldRepo, domain.ScopeMRMerge))
	require.True(t, p.ReadsJournalOf(n, oldID))

	assert.False(t, canWrite(p, newRepo), "canWrite")
	assert.ErrorIs(t, scopeAccess(p, newRepo, domain.ScopeMRMerge), domain.ErrForbidden, "scopeAccess")
	assert.False(t, p.ReadsJournalOf(n, newID), "ReadsJournalOf")

	tokens := mocks.NewTokenStore(t)
	tokens.EXPECT().Get(mock.Anything, "limited").Return(tok, nil)
	intent := &domain.AutoMerge{EnabledBy: domain.CIPusher{Kind: domain.CIPusherToken, TokenID: "limited"}}
	mr := domain.MergeRequest{Repo: n, Number: 1, Source: "feat", Target: "main"}
	_, err = enablerCanMerge(ctx, tokens, intent, mr, oldID, at)
	require.NoError(t, err)
	_, err = enablerCanMerge(ctx, tokens, intent, mr, newID, at)
	assert.ErrorIs(t, err, domain.ErrForbidden, "enablerCanMerge")
}
