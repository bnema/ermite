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

// jobRef names the job of a record: its run and its key.
type jobRef struct {
	run int64
	key string
}

// awaitRecords fetches jobs until it holds one for each record of want, and
// keeps every job it fetched (awaitRecord drops the others, which then come
// back only once their assignment times out).
func awaitRecords(c *ciHarness, r *fakeRunner, want ...jobRef) map[jobRef]*pb.Job {
	c.t.Helper()
	out := map[jobRef]*pb.Job{}
	for range 20 {
		if len(out) == len(want) {
			return out
		}
		j := r.await()
		for _, w := range want {
			if rec := jobByKey(c, w.run, w.key); rec != nil && rec.GetId() == j.GetJobId() && j.GetRunId() == w.run {
				out[w] = j
			}
		}
	}
	c.t.Fatalf("not all of %v were given", want)
	return nil
}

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

	// A dispatched job still checks out through its original private URL.
	cloneOutput, cloneErr := c.clone(first.GetGithubToken(), c.url("/owner/proj"))
	require.NoError(t, cloneErr, cloneOutput)
	code, _, _ := c.apiGet(first.GetGithubToken(), "/repos/owner/proj")
	require.Equal(t, http.StatusOK, code)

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

// sharedLib seeds the private repository shared with the reusable workflow
// lib.yml and an action, and returns its head and the work tree it was pushed
// from.
func (c *ciHarness) sharedLib() (sha, wt string) {
	c.t.Helper()
	c.seed("shared", domain.VisibilityPrivate)
	wt = c.workTree("main")
	c.writeFile(wt, ".github/workflows/lib.yml", []byte(ghCallee))
	c.writeFile(wt, "action.yml", []byte("runs:\n  using: node20\n  main: index.js\n"))
	c.mustGit(wt, "push", "-q", c.urlAuth(adminToken, "/shared.git"), "main")
	return c.bareGit("shared", "rev-parse", "HEAD"), wt
}

// A "uses:" that names a former name of a repository of the server follows the
// rename to that repository, for reusable workflows and actions alike, with the
// access checks of the repository itself; github.com is never asked while the
// rename record exists, not even when the pusher cannot read the repository.
func TestCIUsesFollowsARenamedRepository(t *testing.T) {
	const caller = "on: push\njobs:\n  lib:\n    uses: owner/shared/.github/workflows/lib.yml@main\n"
	for _, tt := range []struct {
		name  string
		token func(c *ciHarness) string
		reads bool
	}{
		{"an owner token", nil, true},
		{"a token that lists the caller only", func(c *ciHarness) string {
			s, _ := c.branchToken([]domain.Scope{domain.ScopeRepoRead, domain.ScopeRepoWrite}, nil, "proj")
			return s
		}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			remote, wf := newFakeRemote(t), newFakeWorkflows(t)
			remote.set("owner/shared", ptrRef("refs/heads/main", shaMain)) // github.com would answer
			wf.set("owner/shared@"+shaMain+":.github/workflows/lib.yml", ghCallee)
			c, runner := newReusableHarness(t, remote, wf)
			sha, _ := c.sharedLib()
			c.renameRepo("shared", "shared2")

			secret := adminToken
			if tt.token != nil {
				secret = tt.token(c)
			}
			c.pushAs(secret, "main", map[string]string{
				".github/workflows/ci.yml":  caller,
				".github/workflows/act.yml": "on: push\njobs:\n  act:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n",
			})
			r := c.awaitRunOf(".github/workflows/ci.yml", 0)
			act := c.awaitRunOf(".github/workflows/act.yml", 0)
			actRef := jobRef{act.GetId(), "act"}
			want := []jobRef{actRef}
			if tt.reads {
				want = append(want, jobRef{r.GetId(), "lib/test"})
			}
			jobs := awaitRecords(c, runner, want...)
			if tt.reads {
				j := jobs[jobRef{r.GetId(), "lib/test"}]
				assert.Contains(t, j.GetContexts(), `"workflow_ref":"owner/shared2/.github/workflows/lib.yml@main"`)
				assert.Contains(t, j.GetContexts(), `"workflow_sha":"`+sha+`"`)
				runner.runJob(j, pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil)
				assert.Equal(t, pb.CiConclusion_CI_CONCLUSION_SUCCESS, c.waitRunDone(r.GetId()).GetConclusion())
			} else {
				c.waitRunDone(r.GetId())
				j := jobByKey(c, r.GetId(), "lib")
				require.NotNil(t, j)
				assert.Equal(t, pb.CiConclusion_CI_CONCLUSION_FAILURE, j.GetConclusion())
				assert.Equal(t, "Unable to resolve action `owner/shared@main`, repository not found", j.GetError(),
					"as for a repository the pusher cannot read under its own name")
			}

			aj := jobs[actRef]
			c.heartbeat(runner, aj)
			got := c.resolve(runner, aj, "owner/shared@main", "owner/Shared/sub@main")
			require.Len(t, got, 2)
			for _, g := range got {
				if !tt.reads {
					assert.Equal(t, "Unable to resolve action `owner/shared@main`, repository not found", got[0].GetError())
					assert.Empty(t, g.GetTarballUrl())
					continue
				}
				require.Empty(t, g.GetError(), g.GetRef())
				assert.Equal(t, pb.ActionSource_ACTION_SOURCE_ERMITE, g.GetSource())
				assert.Equal(t, sha, g.GetResolvedSha())
				assert.Equal(t, "owner/shared2", g.GetNameWithOwner())
				status, _, _ := c.get("/-/github/api/repos/owner/shared2/tarball/"+sha, basic(g.GetToken()))
				assert.Equal(t, http.StatusOK, status)
			}

			assert.False(t, remote.asked("owner/shared"), "github.com is not asked for a former name")
			wf.mu.Lock()
			assert.Empty(t, wf.calls, "nor its files")
			wf.mu.Unlock()
		})
	}
}

// A re-run of the failed jobs reads a reusable workflow of another repository
// of the server by the ID its call resolved to (issue #187): renamed since, it
// is still read; deleted and created again under its name with the same
// commit, the replacement is not.
func TestCIRerunFailedReadsTheCalledRepositoryByID(t *testing.T) {
	const caller = "on: push\njobs:\n  lib:\n    uses: owner/shared/.github/workflows/lib.yml@main\n"
	for _, replaced := range []bool{false, true} {
		name := "renamed"
		if replaced {
			name = "deleted and created again"
		}
		t.Run(name, func(t *testing.T) {
			remote, wf := newFakeRemote(t), newFakeWorkflows(t)
			c, runner := newReusableHarness(t, remote, wf)
			sha, wt := c.sharedLib()
			c.push("main", map[string]string{".github/workflows/ci.yml": caller}, "")
			r := c.awaitRunOf(".github/workflows/ci.yml", 0)
			j := awaitRecord(c, runner, r.GetId(), "lib/test")
			runner.runJob(j, pb.CiConclusion_CI_CONCLUSION_FAILURE, nil)
			require.Equal(t, pb.CiConclusion_CI_CONCLUSION_FAILURE, c.waitRunDone(r.GetId()).GetConclusion())

			if replaced {
				// The same commit in a new repository of the same name: read by
				// name and SHA, the replacement would serve the callee.
				first := c.repoIDOf("shared")
				require.NoError(t, c.forge.Repos.Delete(c.ctx, domain.Root(), c.h("shared")))
				c.seed("shared", domain.VisibilityPrivate)
				c.mustGit(wt, "push", "-q", c.urlAuth(adminToken, "/shared.git"), "main")
				require.NotEqual(t, first, c.repoIDOf("shared"))
				require.Equal(t, sha, c.bareGit("shared", "rev-parse", "HEAD"))
			} else {
				c.renameRepo("shared", "shared2")
			}
			_, err := c.root.run.RerunRun(c.ctx, &pb.RerunRunRequest{Repo: "proj", RunId: r.GetId(), FailedOnly: true})
			require.NoError(t, err)
			if !replaced {
				again := awaitRecord(c, runner, r.GetId(), "lib/test")
				assert.EqualValues(t, 2, again.GetAttempt())
				runner.runJob(again, pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil)
				assert.Equal(t, pb.CiConclusion_CI_CONCLUSION_SUCCESS, c.waitRunDone(r.GetId()).GetConclusion())
				return
			}
			// The call fails, or (the bug) its job is planned from the
			// replacement: either ends the wait.
			c.waitFor("attempt 2", func() bool {
				run := c.getRun(r.GetId()).GetRun()
				return run.GetAttempt() == 2 && (run.GetStatus() == pb.CiStatus_CI_STATUS_COMPLETED || jobByKey(c, r.GetId(), "lib/test") != nil)
			})
			require.Nil(t, jobByKey(c, r.GetId(), "lib/test"), "nothing of the replacement is planned")
			call := jobByKey(c, r.GetId(), "lib")
			require.NotNil(t, call)
			assert.Equal(t, pb.CiConclusion_CI_CONCLUSION_FAILURE, call.GetConclusion())
			assert.Equal(t, "Unable to resolve action `owner/shared@main`, repository not found", call.GetError())
			assert.False(t, remote.asked("owner/shared"))
		})
	}
}

// A job planned before its repository was renamed, but given to a runner only
// after, gets the current name: only the jobs already dispatched keep the old
// one.
func TestCIJobDispatchedAfterRenameUsesTheCurrentName(t *testing.T) {
	c := newSecretsHarness(t, secretsKeyA)
	runner := c.registerRunner("alpha", "ubuntu-latest") // runs are created for registered runners only
	const wf = "on: push\njobs:\n  oidc:\n    runs-on: ubuntu-latest\n    permissions:\n      id-token: write\n    steps:\n      - run: echo\n"
	c.push("main", map[string]string{".github/workflows/o.yml": wf}, "")
	c.waitFor("the job is planned", func() bool {
		rs := c.runs()
		if len(rs) != 1 {
			return false
		}
		jobs := c.getRun(rs[0].GetId()).GetJobs()
		return len(jobs) == 1 && jobs[0].GetName() == "oidc" && jobs[0].GetStatus() == pb.CiStatus_CI_STATUS_QUEUED
	})
	c.renameRepo("proj", "renamed")

	j := runner.await()
	c.heartbeat(runner, j)
	gh := c.ghContext(j)
	assert.Equal(t, "owner/renamed", gh["repository"])
	assert.Equal(t, "owner/renamed", j.GetCache().GetRepository())
	var ctxs map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(j.GetContexts()), &ctxs))
	assert.Equal(t, "owner/renamed", ctxs["job"]["workflow_repository"])
	assert.Equal(t, "owner/renamed/.github/workflows/o.yml@refs/heads/main", ctxs["job"]["workflow_ref"])
	assert.NotContains(t, j.GetContexts(), "owner/proj")
	assert.Equal(t, "repo:owner/renamed:ref:refs/heads/main", c.idTokenClaims(j)["sub"])
}

// A job of a workflow called from another repository of the server, planned
// before that repository was renamed and given to a runner after, names the
// called workflow by its current name: job.workflow_ref and
// workflow_repository, and so the job_workflow_ref of its ID tokens.
func TestCICalleeRenamedBeforeDispatchUsesTheCurrentName(t *testing.T) {
	const callee = "on:\n  workflow_call:\njobs:\n  test:\n    runs-on: ubuntu-latest\n    permissions:\n      id-token: write\n    steps:\n      - run: echo\n"
	const caller = "on: push\njobs:\n  lib:\n    permissions:\n      id-token: write\n    uses: owner/shared/.github/workflows/lib.yml@main\n"
	remote, wf := newFakeRemote(t), newFakeWorkflows(t)
	c, runner := newReusableHarness(t, remote, wf)
	c.seed("shared", domain.VisibilityPrivate)
	wt := c.workTree("main")
	c.writeFile(wt, ".github/workflows/lib.yml", []byte(callee))
	c.mustGit(wt, "push", "-q", c.urlAuth(adminToken, "/shared.git"), "main")
	c.push("main", map[string]string{".github/workflows/ci.yml": caller}, "")
	r := c.awaitRunOf(".github/workflows/ci.yml", 0)
	c.waitFor("the called job is planned", func() bool {
		j := jobByKey(c, r.GetId(), "lib/test")
		return j != nil && j.GetStatus() == pb.CiStatus_CI_STATUS_QUEUED
	})
	c.renameRepo("shared", "shared2")

	j := awaitRecord(c, runner, r.GetId(), "lib/test")
	c.heartbeat(runner, j)
	var ctxs map[string]map[string]any
	require.NoError(t, json.Unmarshal([]byte(j.GetContexts()), &ctxs))
	assert.Equal(t, "owner/shared2", ctxs["job"]["workflow_repository"])
	assert.Equal(t, "owner/shared2/.github/workflows/lib.yml@main", ctxs["job"]["workflow_ref"])
	assert.Equal(t, "owner/proj", ctxs["github"]["repository"], "the github context is the caller's")
	require.NotEmpty(t, j.GetIdTokenRequestToken())
	claims := c.idTokenClaims(j)
	assert.Equal(t, "owner/shared2/.github/workflows/lib.yml@main", claims["job_workflow_ref"])
	assert.Equal(t, "repo:owner/proj:ref:refs/heads/main", claims["sub"])
}

// A reference resolved on github.com is not served from there once its name is
// a former name of a repository of the server: not an action, not a reusable
// workflow, even within the attempt that resolved it.
func TestCIStoredGitHubResolutionStopsAtARenameRecord(t *testing.T) {
	const ref = "owner/shared/.github/workflows/lib.yml@main"
	remote, wf := newFakeRemote(t), newFakeWorkflows(t)
	remote.set("owner/shared", ptrRef("refs/heads/main", shaMain))
	wf.set("owner/shared@"+shaMain+":.github/workflows/lib.yml", ghCallee)
	c, runner := newReusableHarness(t, remote, wf)
	c.push("main", map[string]string{".github/workflows/ci.yml": "on: push\njobs:\n" +
		"  first:\n    uses: " + ref + "\n" +
		"  gate:\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo\n" +
		"  later:\n    needs: gate\n    uses: " + ref + "\n"}, "")
	r := c.awaitRunOf(".github/workflows/ci.yml", 0)
	jobs := awaitRecords(c, runner, jobRef{r.GetId(), "first/test"}, jobRef{r.GetId(), "gate"})
	first := jobs[jobRef{r.GetId(), "first/test"}]
	c.heartbeat(runner, first)
	got := c.resolve(runner, first, "owner/shared@main")
	require.Empty(t, got[0].GetError())
	require.Equal(t, pb.ActionSource_ACTION_SOURCE_GITHUB, got[0].GetSource(), "github.com first")

	// The name becomes a former name of a repository of the server.
	c.seed("shared", domain.VisibilityPrivate, "action.yml")
	c.renameRepo("shared", "shared2")
	c.repo = "proj"

	got = c.resolve(runner, first, "owner/shared@main")
	assert.Equal(t, "Unable to resolve action `owner/shared@main`, repository not found", got[0].GetError())
	assert.Empty(t, got[0].GetTarballUrl(), "not github.com's archive")

	gate := jobs[jobRef{r.GetId(), "gate"}]
	runner.runJob(gate, pb.CiConclusion_CI_CONCLUSION_SUCCESS, nil)
	c.waitFor("the later call", func() bool {
		j := jobByKey(c, r.GetId(), "later")
		return jobByKey(c, r.GetId(), "later/test") != nil || (j != nil && j.GetStatus() == pb.CiStatus_CI_STATUS_COMPLETED)
	})
	require.Nil(t, jobByKey(c, r.GetId(), "later/test"), "not read from github.com")
	later := jobByKey(c, r.GetId(), "later")
	assert.Equal(t, pb.CiConclusion_CI_CONCLUSION_FAILURE, later.GetConclusion())
	assert.Equal(t, "Unable to resolve action `owner/shared@main`, repository not found", later.GetError())
	wf.mu.Lock()
	assert.Equal(t, []string{"owner/shared@" + shaMain + ":.github/workflows/lib.yml"}, wf.calls, "fetched once, before the rename")
	wf.mu.Unlock()
}
