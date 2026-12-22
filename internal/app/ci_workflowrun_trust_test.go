// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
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
	run := c.buildThenFollowRun(runner)
	return run, runner.await()
}

// buildThenFollowRun is buildThenFollow without fetching the follow job. The
// run is planned when it returns: the server writes it no more until a runner
// takes its job.
func (c *ciHarness) buildThenFollowRun(runner *fakeRunner) *pb.Run {
	c.t.Helper()
	c.push("owner-br", map[string]string{".github/workflows/build.yml": workflowRunBuildWorkflow}, "")
	c.waitFor("the build run", func() bool { return len(c.runsOf("build")) == 1 })
	require.True(c.t, c.runsOf("build")[0].GetTrusted(), "the owner's build run is trusted")
	runner.runJob(runner.await(), pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil, "ok")
	c.waitFor("the follow run", func() bool { return len(c.runsOf("follow")) == 1 })
	run := c.runsOf("follow")[0]
	c.waitFor("the follow job is ready", func() bool {
		jobs, err := c.forge.store.CI().ListJobs(c.ctx, run.GetId(), 1)
		require.NoError(c.t, err)
		return len(jobs) == 1 && jobs[0].Phase == domain.CIPhaseReady
	})
	return run
}

// toOldTrustPolicy rewrites a stored run as one created before the trust
// policy existed, keeping its stored trust.
func (c *ciHarness) toOldTrustPolicy(runID int64) {
	c.t.Helper()
	store := c.forge.store.CI()
	stored, err := store.GetRun(c.ctx, c.id("proj"), runID)
	require.NoError(c.t, err)
	require.True(c.t, stored.Trusted)
	require.Equal(c.t, domain.CITrustPolicy, stored.TrustPolicy, "a new run stores the policy")
	stored.TrustPolicy = 0
	_, err = store.Apply(c.ctx, ports.CIWrite{RepoID: c.repoIDOf("proj"), Runs: []domain.CIRun{stored}})
	require.NoError(c.t, err)
}

// assertNoPrivilege checks a job got none of what a trusted run gets.
func assertNoPrivilege(t *testing.T, j *pb.Job) {
	t.Helper()
	assert.False(t, j.GetTrusted())
	assert.Empty(t, j.GetSecrets())
	assert.Equal(t, "read", levelsOf(j)["contents"], "no write token")
	assert.Empty(t, j.GetIdTokenRequestToken(), "no OIDC token")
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
	def, _, err := c.forge.git.DefaultBranch(c.ctx, c.repoIDOf("proj"))
	require.NoError(t, err)
	require.Equal(t, "agent/y", def, "the agent's branch is the default branch")

	run, job := c.buildThenFollow(runner)
	assert.Equal(t, "workflow_run", run.GetEvent())
	assert.False(t, run.GetTrusted(), "the owner's run does not make an agent's workflow trusted")
	assertNoPrivilege(t, job)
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

	// The owner's re-run of it stays trusted: the trust policy is stored.
	runner.runJob(job, pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil, "ok")
	_, err := c.root.run.RerunRun(c.ctx, &pb.RerunRunRequest{Repo: "proj", RunId: run.GetId()})
	require.NoError(t, err)
	again := runner.await()
	assert.True(t, again.GetTrusted())
	assert.Equal(t, map[string]string{"FOLLOW_TOKEN": "s3cret"}, again.GetSecrets())
}

// A queued job of a workflow_run run stored trusted under the old policy gets
// nothing either, and the run shows it is not trusted while it is open.
func TestWorkflowRunQueuedUnderTheOldPolicyIsNotTrusted(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	c.setSecret(repoScope("proj"), "FOLLOW_TOKEN", "s3cret")
	c.push("main", map[string]string{".github/workflows/follow.yml": workflowRunSecretWorkflow}, "")
	run := c.buildThenFollowRun(runner)
	c.toOldTrustPolicy(run.GetId())

	assert.False(t, c.getRun(run.GetId()).GetRun().GetTrusted(), "an open run shows the trust its jobs get")
	assertNoPrivilege(t, runner.await())
}

// A workflow_run run stored trusted before the trust policy existed may have
// been trusted by mistake: the owner's re-run of it gets nothing, and the
// re-run lowers the stored trust of the run.
func TestWorkflowRunTrustedUnderTheOldPolicyIsNotTrustedOnRerun(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	c.setSecret(repoScope("proj"), "FOLLOW_TOKEN", "s3cret")
	c.push("main", map[string]string{".github/workflows/follow.yml": workflowRunSecretWorkflow}, "")
	run, job := c.buildThenFollow(runner)
	runner.runJob(job, pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil, "ok")
	c.toOldTrustPolicy(run.GetId())
	assert.True(t, c.getRun(run.GetId()).GetRun().GetTrusted(), "a completed run shows the trust its jobs had")

	_, err := c.root.run.RerunRun(c.ctx, &pb.RerunRunRequest{Repo: "proj", RunId: run.GetId()})
	require.NoError(t, err)
	assertNoPrivilege(t, runner.await())
	stored, err := c.forge.store.CI().GetRun(c.ctx, c.id("proj"), run.GetId())
	require.NoError(t, err)
	assert.False(t, stored.Trusted)
	assert.Zero(t, stored.TrustPolicy, "a re-run keeps the policy of the run")
}
