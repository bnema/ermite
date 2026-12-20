// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// renameRepo renames the repository from to to, as root, and makes the
// harness name it by its new name.
func (c *ciHarness) renameRepo(from, to string) {
	c.t.Helper()
	n := c.h(to)
	_, err := c.forge.Repos.Update(c.ctx, domain.Root(), c.h(from), ports.UpdateRepoParams{NewName: &n})
	require.NoError(c.t, err)
	if c.repo == from {
		c.repo = to
	}
}

// idTokenClaims is the claims of an ID token of the job.
func (c *ciHarness) idTokenClaims(j *pb.Job) map[string]any {
	c.t.Helper()
	status, tok := c.idToken(j, j.GetIdTokenRequestToken(), "")
	require.Equal(c.t, http.StatusOK, status, tok)
	_, claims := c.verifyIDToken(tok)
	return claims
}

// A job given to a runner before its repository is renamed keeps the name it
// was given; a re-run after the rename uses the new name everywhere: the github
// context and its event, the job context, the ID tokens, the cache scope, the
// archive tokens of its actions, and the clone URL of the checkout. The
// repository ID does not change.
func TestCIRerunAfterRenameUsesTheCurrentName(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	const wf = "on: push\njobs:\n  oidc:\n    runs-on: ubuntu-latest\n    permissions:\n      id-token: write\n      contents: read\n    steps:\n      - run: echo\n"
	c.push("main", map[string]string{".github/workflows/o.yml": wf}, "")
	id := c.repoIDOf("proj")
	first := runner.await()
	c.heartbeat(runner, first)

	c.renameRepo("proj", "renamed")

	// Dispatched before: the old name, and still matching its cache scope.
	gh := c.ghContext(first)
	assert.Equal(t, "owner/proj", gh["repository"])
	assert.Equal(t, "owner/proj", first.GetCache().GetRepository())
	assert.Equal(t, "repo:owner/proj:ref:refs/heads/main", c.idTokenClaims(first)["sub"], "its contexts were fixed at dispatch")
	runner.runJob(first, pb.CiConclusion_CI_CONCLUSION_FAILURE, nil)
	runID := first.GetRunId()
	c.waitRunDone(runID)

	_, err := c.root.run.RerunRun(c.ctx, &pb.RerunRunRequest{Repo: "renamed", RunId: runID})
	require.NoError(t, err)
	again := runner.await()
	require.EqualValues(t, 2, again.GetAttempt())
	c.heartbeat(runner, again)

	gh = c.ghContext(again)
	assert.Equal(t, "owner/renamed", gh["repository"])
	assert.Equal(t, string(id), gh["repository_id"], "the same repository")
	assert.Equal(t, "owner/renamed/.github/workflows/o.yml@refs/heads/main", gh["workflow_ref"])
	assert.Equal(t, "git://example.test/owner/renamed.git", gh["repositoryUrl"])
	ev := gh["event"].(map[string]any)
	repo := ev["repository"].(map[string]any)
	assert.Equal(t, "renamed", repo["name"])
	assert.Equal(t, "owner/renamed", repo["full_name"])
	assert.Equal(t, "http://example.test/owner/renamed", repo["html_url"])
	assert.Equal(t, "http://example.test/owner/renamed.git", repo["clone_url"])
	assert.Equal(t, "http://example.test/-/github/api/repos/owner/renamed", repo["url"])
	assert.Contains(t, ev["compare"], "http://example.test/owner/renamed/")
	raw, err := json.Marshal(gh)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "owner/proj", "no former name is left")
	var ctxs map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(again.GetContexts()), &ctxs))
	assert.Equal(t, "owner/renamed", ctxs["job"]["workflow_repository"])
	assert.Equal(t, "owner/renamed/.github/workflows/o.yml@refs/heads/main", ctxs["job"]["workflow_ref"])

	// The cache scope agrees with github.repository (the runner refuses the
	// cache otherwise), and is keyed by the same ID.
	assert.Equal(t, "owner/renamed", again.GetCache().GetRepository())
	assert.Equal(t, string(id), again.GetCache().GetRepositoryId())

	claims := c.idTokenClaims(again)
	assert.Equal(t, "repo:owner/renamed:ref:refs/heads/main", claims["sub"])
	assert.Equal(t, "owner/renamed", claims["repository"])
	assert.Equal(t, "owner/renamed/.github/workflows/o.yml@refs/heads/main", claims["workflow_ref"])
	assert.Equal(t, "owner/renamed/.github/workflows/o.yml@refs/heads/main", claims["job_workflow_ref"])
	assert.Equal(t, string(id), claims["repository_id"])

	// Checkout clones the URL of github.repository with the job's token.
	out, err := c.clone(again.GetGithubToken(), c.url("/"+gh["repository"].(string)))
	require.NoError(t, err, out)

	// An action of the repository: the archive under the current name, which
	// its archive token downloads.
	sha := c.bareGit("renamed", "rev-parse", "HEAD")
	got := c.resolve(runner, again, "owner/renamed@main")
	require.Len(t, got, 1)
	require.Empty(t, got[0].GetError())
	assert.Equal(t, "owner/renamed", got[0].GetNameWithOwner())
	assert.Equal(t, "http://example.test/-/github/api/repos/owner/renamed/tarball/"+sha, got[0].GetTarballUrl())
	status, _, _ := c.get("/-/github/api/repos/owner/renamed/tarball/"+sha, basic(got[0].GetToken()))
	assert.Equal(t, http.StatusOK, status)
}
