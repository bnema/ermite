// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

func TestWorkflowAdministrationRejectsAReplacementRepository(t *testing.T) {
	for _, op := range []string{"disable", "enable"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			e := newSettings(t, 0)
			old, err := e.store.Get(ctx, e.repo)
			require.NoError(t, err)
			state := e.store.CI()
			const path = ".github/workflows/test.yml"
			meta := mocks.NewRepoMetaStore(t)
			meta.EXPECT().Get(mock.Anything, e.repo).RunAndReturn(func(ctx context.Context, _ domain.RepoName) (domain.Repo, error) {
				id := replaceSettingsRepo(t, e, old)
				if op == "enable" {
					require.NoError(t, state.DisableWorkflow(ctx, e.repo, id, path, now))
				}
				return old, nil
			}).Once()
			ci := usecase.NewCI(ctx, usecase.CIConfig{Owner: "owner", Meta: meta, WorkflowState: state, Clock: &fakeClock{t: now}})
			t.Cleanup(func() { ci.Close(context.WithoutCancel(ctx)) })
			p := domain.TokenPrincipal(domain.Token{Scopes: []domain.Scope{domain.ScopeRepoAdmin}, RepoIDs: []domain.RepoID{old.ID}})
			if op == "disable" {
				_, err = ci.DisableWorkflow(ctx, p, e.repo, path)
			} else {
				_, err = ci.EnableWorkflow(ctx, p, e.repo, path)
			}
			require.ErrorIs(t, err, domain.ErrNotFound)
			cur, err := e.store.Get(ctx, e.repo)
			require.NoError(t, err)
			off, err := state.DisabledWorkflows(ctx, cur.ID)
			require.NoError(t, err)
			if op == "enable" {
				assert.Equal(t, []string{path}, off)
			} else {
				assert.Empty(t, off)
			}
		})
	}
}
