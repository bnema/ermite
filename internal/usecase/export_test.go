// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"crypto/rsa"
	"slices"
	"strconv"
	"time"

	"bnema.dev/ermite-actions/expr"
	"bnema.dev/ermite-actions/template"
	"bnema.dev/ermite-actions/workflow"
	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// RepoNumber exposes repoNumber to the tests.
func RepoNumber(id domain.RepoID) int64 { return repoNumber(id) }

// RepoNodeID is the node_id of a repository object of the given number.
func RepoNodeID(n int64) string { return nodeID("010", "Repository", n) }

// Sweep exposes the daily sweep to the tests.
func (c *CI) Sweep(ctx context.Context) { c.sweep(ctx) }

// TouchPushedAt exposes touchPushedAt to the tests.
func TouchPushedAt(ctx context.Context, meta ports.RepoMetaStore, name domain.RepoName, id domain.RepoID, now time.Time) (domain.Repo, error) {
	return touchPushedAt(ctx, meta, name, id, now)
}

// TouchActiveAt exposes touchActiveAt to the tests.
func TouchActiveAt(ctx context.Context, meta ports.RepoMetaStore, repo domain.Repo, now time.Time) (domain.Repo, error) {
	return touchActiveAt(ctx, meta, repo, now)
}

// RunTitle gives the title of a run as startRun sets it: the evaluated
// run-name, else commitTitle.
func (c *CI) RunTitle(ctx context.Context, wf *workflow.Workflow, githubJSON, commitTitle string) string {
	if name, ok := c.evalRunName(ctx, wf, githubJSON, expr.NewDictionary()); ok {
		return name
	}
	return commitTitle
}

// CheckRunID exposes checkRunID to the tests.
func CheckRunID(ctx context.Context, run domain.CIRun, index, combo int) int64 {
	return checkRunID(ctx, run, index, combo)
}

// SecretUse is the result of SecretsUsedBy.
type SecretUse = secretUse

// SecretsUsedBy exposes secretsUsedBy to the tests.
func SecretsUsedBy(workflowYAML, jobID string) SecretUse {
	return secretsUsedBy(workflowYAML, jobID)
}

// SecretWalks is the number of YAML walks made so far.
func SecretWalks() int64 { return secretWalks.Load() }

// SecretUseCache is a wfCache exposed to the tests.
type SecretUseCache struct{ c *wfCache }

// NewSecretUseCache builds a cache for up to max runs.
func NewSecretUseCache(max int) *SecretUseCache { return &SecretUseCache{newWfCache(max)} }

// Use is wfCache.secretUse.
func (s *SecretUseCache) Use(runID int64, yaml, jobKey string) SecretUse {
	return s.c.secretUse(runID, yaml, jobKey)
}

// Drop is wfCache.drop.
func (s *SecretUseCache) Drop(runID int64) { s.c.drop(runID) }

// EvalConcurrency exposes evalConcurrency to the tests.
func EvalConcurrency(ctx context.Context, tok template.Token, env template.Env) (domain.CIConcurrency, error) {
	return evalConcurrency(ctx, tok, env)
}

// MatchPullRequest exposes the pull_request filter to the tests.
func MatchPullRequest(wf *workflow.Workflow, action, base string, files []string, truncated bool) bool {
	return matchPullRequest(wf, "pull_request", action, base, files, truncated)
}

// MatchPullRequestTarget exposes the pull_request_target filter to the tests.
func MatchPullRequestTarget(wf *workflow.Workflow, action, base string, files []string, truncated bool) bool {
	return matchPullRequest(wf, "pull_request_target", action, base, files, truncated)
}

// MatchWorkflowRun exposes the workflow_run filter to the tests.
func MatchWorkflowRun(wf *workflow.Workflow, name, action, headBranch string) bool {
	return matchWorkflowRun(wf, name, action, headBranch)
}

// ResolveDispatchInputs exposes resolveDispatchInputs to the tests.
func ResolveDispatchInputs(defs []workflow.Input, given map[string]string) (map[string]string, error) {
	return resolveDispatchInputs(defs, given)
}

// PullFilesLink exposes the Link header of the files endpoint to the tests.
func PullFilesLink(base string, page, perPage, total int) string {
	return pullFilesLink(base, page, perPage, total)
}

// FilePatch exposes the patch text of a file of the files endpoint to the tests.
func FilePatch(f domain.FileDiff) (string, bool) { return filePatch(f) }

// PullTipsTrusted exposes the trust check of an activity of a merge request to
// the tests, on a CI that has cfg and no workers.
func PullTipsTrusted(ctx context.Context, cfg CIConfig, repo domain.RepoName, id domain.RepoID, ev ports.PullRequestEvent) (bool, domain.ObjectID) {
	return (&CI{cfg: cfg}).pullTipsTrusted(ctx, repo, id, ev)
}

// Thumbprint exposes thumbprint to the tests.
func Thumbprint(pub *rsa.PublicKey) string { return thumbprint(pub) }

// IDTokenClaims gives the claims idTokenClaims builds, decoded.
func IDTokenClaims(contextsJSON, environment, issuer, audience string, at time.Time) (map[string]any, []string, error) {
	claims, err := idTokenClaims(contextsJSON, environment, idTokenMeta{issuer: issuer, audience: audience, jti: "jti", now: at})
	if err != nil {
		return nil, nil, err
	}
	out := make(map[string]any, len(claims))
	keys := make([]string, 0, len(claims))
	for _, p := range claims {
		out[p.k] = p.v
		keys = append(keys, p.k)
	}
	return out, keys, nil
}

// SignForTest signs claims (in the order of their keys) with the signing key.
func (o *OIDC) SignForTest(claims map[string]any) (string, error) {
	keys := make([]string, 0, len(claims))
	for k := range claims {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make(ordered, 0, len(keys))
	for _, k := range keys {
		out = append(out, pair{k, claims[k]})
	}
	return o.sign(out)
}

// DifficultyFor exposes the adaptive difficulty with the production base and
// cap to the tests.
func DifficultyFor(perAddr, global int) int {
	return difficultyFor(baseDifficulty, maxDifficulty, perAddr, global)
}

// Production parameters of the submission, for the tests.
const (
	BaseDifficulty = baseDifficulty
	MaxDifficulty  = maxDifficulty
	MinFillTime    = minFillTime
	ChallengeTTL   = challengeTTL
)

// SpentLen is the number of nonces the submission remembers as spent.
func (s *IssueSubmissions) SpentLen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.spent)
}

// FillSpent fills the spent set with n unexpired nonces.
func (s *IssueSubmissions) FillSpent(n int, exp time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range n {
		s.spent["fill"+strconv.Itoa(i)] = exp
	}
}

// MaxSpent is the bound of the spent set.
const MaxSpent = maxSpent

// SetAfterMergeGate makes the post-merge goroutine of m run f before anything
// else, to place a test between a merge and its side effects.
func (m *MergeRequests) SetAfterMergeGate(f func()) { m.afterGate = f }

// ScheduledRetries gives the number of retries waiting in the scheduler.
func (s *Mergeability) ScheduledRetries() int {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	return len(s.heap)
}

// RetryAttempts gives the number of repositories whose
// failed attempts are counted.
func (s *Mergeability) RetryAttempts() int {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	return len(s.retries)
}

// ReconcileForTest runs a repository pass synchronously without workers.
func (s *Mergeability) ReconcileForTest(repo domain.RepoID) bool { return s.reconcile(repo) }

// RetryForTest schedules a retry of repo as a failed pass does.
func (s *Mergeability) RetryForTest(repo domain.RepoID) { s.retry(repo) }

// RetryDoneForTest forgets the retries of repo as a successful pass does.
func (s *Mergeability) RetryDoneForTest(repo domain.RepoID) { s.retryDone(repo) }

// RetryDueForTest gives the deadline of the retry scheduled for repo.
func (s *Mergeability) RetryDueForTest(repo domain.RepoID) (time.Time, bool) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	for _, it := range s.heap {
		if it.key == repo {
			return it.due, true
		}
	}
	return time.Time{}, false
}

// PopDueForTest is the scheduler step taken when the timer armed for the
// retry (repo, due) fires. It gives the repositories it released.
func (s *Mergeability) PopDueForTest(repo domain.RepoID, due time.Time) []domain.RepoID {
	return s.popDue(retryItem{key: repo, due: due})
}

// WindowLimits exposes windowLimits to the tests.
var WindowLimits = windowLimits

// SetChecks installs a checks reader before starting a test evaluator.
func (m *MergeRequests) SetChecks(checks ports.CIChecksReader) { m.checks = checks }

// Evaluate exposes a single synchronous pass without starting workers.
func (s *AutoMerge) Evaluate(repo domain.RepoID) bool { return s.evaluate(repo) }

// QueuePush exposes the normal trigger queue for activity accounting tests.
func (c *CI) QueuePush(ctx context.Context, repo domain.RepoName, id domain.RepoID) {
	c.enqueue(ctx, repo, id, []domain.RefUpdate{{Ref: "refs/heads/main"}}, "owner", domain.PusherOf(domain.Root()), true)
}

// PlanQueuedPush handles the next queued trigger without starting workers.
func (c *CI) PlanQueuedPush() { c.planPush(<-c.queue) }

// PlanQueuedPushUpdates plans the next queued push and returns its updates.
func (c *CI) PlanQueuedPushUpdates() []domain.RefUpdate {
	t := <-c.queue
	c.planPush(t)
	return t.updates
}

// QueuePull exposes the pull activity queue for accounting tests.
func (c *CI) QueuePull(repo domain.RepoName, id domain.RepoID, number int64) {
	c.queuePullEvent(pullEvent{repo: repo, repoID: id, number: number})
}

// FinishQueuedPull completes one test activity without planning workflows.
func (c *CI) FinishQueuedPull() {
	e := <-c.pull.events
	c.finishPull(e.key())
	c.kickAutoMerge(c.ctx, e.repoID)
}

// SetWorkflowTrigger installs the merge hook before evaluation.
func (m *MergeRequests) SetWorkflowTrigger(t ports.WorkflowTrigger) { m.ci = t }

// UnderRunLock exposes the production run lock to test nonblocking triggers.
func (c *CI) UnderRunLock(id int64, fn func()) {
	lock := c.runLock(id)
	lock.Lock()
	defer lock.Unlock()
	fn()
}

// UnderRepoLock holds the production merge lock while a test interleaves a kick.
func (m *MergeRequests) UnderRepoLock(ctx context.Context, repo domain.RepoID, fn func()) error {
	unlock, err := m.lockRepo(ctx, repo)
	if err != nil {
		return err
	}
	defer unlock()
	fn()
	return nil
}

// WorkflowMatches exposes the --workflow filter of a run listing to the tests.
func WorkflowMatches(r domain.CIRun, workflow string) bool { return workflowMatches(r, workflow) }

// ImplicitRunConcurrency exposes the event policy to external unit tests.
var ImplicitRunConcurrency = implicitRunConcurrency

// StartPullRunsForTest starts the pull_request runs of an activity of mr at
// head, as the event worker does for a clean merge.
func (c *CI) StartPullRunsForTest(ctx context.Context, mr domain.MergeRequest, action string, head domain.ObjectID) error {
	e := pullEvent{repo: mr.Repo, number: mr.Number, action: action, targetBranch: mr.Target, head: head, run: true}
	return c.startPullRuns(ctx, e, mr, pullState{head: head, merge: head, clean: true}, false)
}

// StartQueuedPullRuns takes the next queued activity and starts its
// pull_request runs for a clean merge at its head; it returns the action.
func (c *CI) StartQueuedPullRuns(ctx context.Context, mr domain.MergeRequest) (string, error) {
	e := <-c.pull.events
	defer c.finishPull(e.key())
	return e.action, c.startPullRuns(ctx, e, mr, pullState{head: e.head, merge: e.head, clean: true}, false)
}

// AnonymousWatchClients counts the client entries in the anonymous registry.
func (e *Events) AnonymousWatchClients() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.anonClients)
}

// ScheduleRepoForTest starts the scheduled workflows of repo due at minute, as
// a pass of the scheduler does.
func (c *CI) ScheduleRepoForTest(ctx context.Context, repo domain.Repo, minute time.Time) error {
	return c.scheduleRepo(ctx, repo, minute)
}

// HandleRunEventForTest handles the workflow_run event of run, as the run
// event worker does.
func (c *CI) HandleRunEventForTest(ctx context.Context, id domain.RepoID, run domain.CIRun, action string) error {
	return c.handleRunEvent(ctx, runEvent{repoID: id, run: run, action: action, log: zerowrap.FromCtx(ctx)})
}
