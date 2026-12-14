// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
)

// CI-3 D1, D5: a workflow_run run executes the workflow of the default branch
// tip, so it is trusted only when the triggering run is and a trusted principal
// set that tip.

const workflowRunSecretWorkflow = `name: follow
on:
  workflow_run:
    workflows: [build]
    types: [completed]
permissions:
  contents: write
  id-token: write
jobs:
  j:
    runs-on: ubuntu-latest
    steps:
      - run: echo ${{ secrets.FOLLOW_TOKEN }}
`

const workflowRunBuildWorkflow = "name: build\non: push\njobs:\n  j:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo hi\n"

// buildThenFollow has the owner push a build workflow on a branch and waits for
// the workflow_run run it triggers once the build completed.
func (c *ciHarness) buildThenFollow(runner *fakeRunner) (*pb.Run, *pb.Job) {
	c.t.Helper()
	c.push("owner-br", map[string]string{".github/workflows/build.yml": workflowRunBuildWorkflow}, "")
	c.waitFor("the build run", func() bool { return len(c.runsOf("build")) == 1 })
	require.True(c.t, c.runsOf("build")[0].GetTrusted(), "the owner's build run is trusted")
	runner.runJob(runner.await(), pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil, "ok")
	c.waitFor("the follow run", func() bool { return len(c.runsOf("follow")) == 1 })
	return c.runsOf("follow")[0], runner.await()
}

func TestWorkflowRunOnADefaultBranchAnAgentSetIsNotTrusted(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	c.setSecret(repoScope("proj"), "FOLLOW_TOKEN", "s3cret")
	// The repository is empty: the first branch pushed becomes the default
	// branch, whoever pushes it.
	secret, _ := c.branchToken(scopes(domain.ScopeRepoRead, domain.ScopeRepoWrite), []string{"agent/"}, "proj")
	c.mustGit(c.wt, "checkout", "-q", "-b", "agent/y")
	c.writeFile(c.wt, ".github/workflows/follow.yml", []byte(workflowRunSecretWorkflow))
	c.mustGit(c.wt, "push", "-q", c.urlAuth(secret, "/proj.git"), "agent/y")
	def, _, err := c.forge.git.DefaultBranch(c.ctx, c.name("proj"))
	require.NoError(t, err)
	require.Equal(t, "agent/y", def, "the agent's branch is the default branch")

	run, job := c.buildThenFollow(runner)
	assert.Equal(t, "workflow_run", run.GetEvent())
	assert.False(t, run.GetTrusted(), "the owner's run does not make an agent's workflow trusted")
	assert.False(t, job.GetTrusted())
	assert.Empty(t, job.GetSecrets())
	assert.Equal(t, "read", levelsOf(job)["contents"], "no write token")
	assert.Empty(t, job.GetIdTokenRequestToken(), "no OIDC token")
}

func TestWorkflowRunOnTheOwnersDefaultBranchIsTrusted(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	c.setSecret(repoScope("proj"), "FOLLOW_TOKEN", "s3cret")
	c.push("main", map[string]string{".github/workflows/follow.yml": workflowRunSecretWorkflow}, "")

	run, job := c.buildThenFollow(runner)
	assert.True(t, run.GetTrusted())
	assert.Equal(t, map[string]string{"FOLLOW_TOKEN": "s3cret"}, job.GetSecrets())
	assert.Equal(t, "write", levelsOf(job)["contents"])
	assert.NotEmpty(t, job.GetIdTokenRequestToken())
}
