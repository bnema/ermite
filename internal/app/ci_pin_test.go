// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// The first push to a name that does not exist creates the repository during
// that push; the push carries the ID of the repository it created, so its
// workflows run there. Run creation is pinned to that ID, never to a time
// compared with the repository's CreatedAt, which the push precedes.
func TestCIPushToCreateRunsTheWorkflowOfTheFirstPush(t *testing.T) {
	c := newCIHarness(t, nil)
	c.registerRunner("alpha", "ubuntu-latest")
	c.repo = "fresh"
	_, err := c.forge.store.Get(c.ctx, c.name(c.repo))
	require.ErrorIs(t, err, domain.ErrNotFound, "the push creates it")

	c.wt = c.workTree("main")
	sha := c.push("main", map[string]string{".github/workflows/ci.yml": ciWorkflow}, "")

	c.waitFor("the first push starts a run", func() bool { return len(c.runs()) == 1 })
	run := c.runs()[0]
	assert.Equal(t, "push", run.GetEvent())
	assert.Equal(t, sha, run.GetSha())
	repo, err := c.forge.store.Get(c.ctx, c.name(c.repo))
	require.NoError(t, err)
	src, err := c.forge.store.CI().GetRunSource(c.ctx, run.GetId())
	require.NoError(t, err)
	assert.Equal(t, repo.ID, src.RepoID, "the run is stored in the repository the push created")
}
