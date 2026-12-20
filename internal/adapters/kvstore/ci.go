// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of CI. <scope> is the repository's ID (see repoScope), so a
// rename leaves these keys where they are; it holds no '/', so a prefix ending
// in "/" never matches another repository. Ids are zero-padded so that keys
// sort numerically. Job records are keyed by run, attempt of the run and job
// id.
//
//	run/<scope>/<id:020d>                CIRun
//	runsrc/<id:020d>                     CIRunSource (repo_id: the repository)
//	job/<run:020d>/<attempt:010d>/<id>   CIJob (repo_id: the repository)
//	jobctx/<run:020d>/<attempt:010d>/<id> contexts JSON
//	check/<scope>/<sha>/<check id>       CICheck
//	runseq                               Sequence: last run id
//	runnum/<scope>/<workflow path>       Sequence: last run number
//	runner/<id>, runnername/<name>, runnertoken/<hash>
//
// Indexes, derived from the job and run records by every write:
//
//	ciopen/<id:020d>                     run not completed (value: <scope> of its repository)
//	ciready/<ready_at:020d>/<job key>    job waiting for a runner
//	ciactive/<job key>                   job assigned or running
//	jobtoken/<hash>                      job token (value: job key)
//	concur/<scope>/<key(group)>          concurrency group (ci_concurrency.go)
//	cireftip/<scope>/<ref>               who moves a branch or tag to its object (ci_tip.go)
//
// The records named by a global ID store the ID of their repository, never
// only its name: a rename rewrites none of them. A reader that returns a name
// reads the current one from the ID reservation (nameOfScope); a record whose
// repository no longer exists is not found.
//
// The job repository tokens and the action resolutions are in ci_token.go, the
// annotations in ci_annotation.go.
const (
	runPrefix     = "run/"
	runSrcPrefix  = "runsrc/"
	jobPrefix     = "job/"
	jobCtxPrefix  = "jobctx/"
	checkPrefix   = "check/"
	runSeqKey     = "runseq"
	runNumPrefix  = "runnum/"
	runnerPrefix  = "runner/"
	runnerName    = "runnername/"
	runnerTokPref = "runnertoken/"
	openPrefix    = "ciopen/"
	readyPrefix   = "ciready/"
	activePrefix  = "ciactive/"
	jobTokPrefix  = "jobtoken/"
	idFormat      = "%020d"
)

// CI is the ermite-kv backed ports.CIStore. It shares the database of the
// Store it comes from.
type CI struct {
	db *kv.DB
}

var _ ports.CIStore = (*CI)(nil)

// CI returns the CI store over the same database. It is valid until the Store
// is closed.
func (s *Store) CI() *CI { return &CI{db: s.db} }

func runKey(sc repoScope, id int64) []byte {
	return []byte(runsPrefix(sc) + fmt.Sprintf(idFormat, id))
}
func runsPrefix(sc repoScope) string { return sc.prefix(runPrefix) }
func runSrcKey(id int64) []byte      { return []byte(runSrcPrefix + fmt.Sprintf(idFormat, id)) }
func openKey(id int64) []byte        { return []byte(openPrefix + fmt.Sprintf(idFormat, id)) }
func jobsPrefix(runID int64) string  { return jobPrefix + fmt.Sprintf(idFormat, runID) + "/" }
func jobAttemptPrefix(runID int64, attempt int32) string {
	return jobsPrefix(runID) + fmt.Sprintf("%010d", attempt) + "/"
}
func jobRef(runID int64, attempt int32, id string) string {
	return jobAttemptPrefix(runID, attempt) + id
}
func jobKey(runID int64, attempt int32, id string) []byte { return []byte(jobRef(runID, attempt, id)) }
func jobContextsKey(runID int64, attempt int32, id string) []byte {
	return []byte(jobCtxPrefix + strings.TrimPrefix(jobRef(runID, attempt, id), jobPrefix))
}

func checksPrefix(sc repoScope, sha string) string {
	return sc.prefix(checkPrefix) + sha + "/"
}
func checkKey(sc repoScope, sha, id string) []byte {
	return []byte(checksPrefix(sc, sha) + id)
}
func runNumKey(sc repoScope, workflow string) []byte {
	return []byte(sc.prefix(runNumPrefix) + workflow)
}
func readyKey(at time.Time, ref string) []byte {
	return []byte(readyPrefix + fmt.Sprintf(idFormat, at.UnixNano()) + "/" + ref)
}
func activeKey(ref string) []byte { return []byte(activePrefix + ref) }
func jobTokenKey(h domain.TokenHash) []byte {
	return []byte(jobTokPrefix + h.String())
}

// --- encoding ---

func encodeStatus(s domain.CIStatus) storagepb.CIStatus {
	switch s {
	case domain.CIQueued:
		return storagepb.CIStatus_CI_STATUS_QUEUED
	case domain.CIInProgress:
		return storagepb.CIStatus_CI_STATUS_IN_PROGRESS
	case domain.CICompleted:
		return storagepb.CIStatus_CI_STATUS_COMPLETED
	case domain.CIPending:
		return storagepb.CIStatus_CI_STATUS_PENDING
	}
	return storagepb.CIStatus_CI_STATUS_UNSPECIFIED
}

func decodeStatus(s storagepb.CIStatus) domain.CIStatus {
	switch s {
	case storagepb.CIStatus_CI_STATUS_IN_PROGRESS:
		return domain.CIInProgress
	case storagepb.CIStatus_CI_STATUS_COMPLETED:
		return domain.CICompleted
	case storagepb.CIStatus_CI_STATUS_PENDING:
		return domain.CIPending
	}
	return domain.CIQueued
}

var conclusions = []struct {
	d domain.CIConclusion
	p storagepb.CIConclusion
}{
	{domain.CISuccess, storagepb.CIConclusion_CI_CONCLUSION_SUCCESS},
	{domain.CIFailure, storagepb.CIConclusion_CI_CONCLUSION_FAILURE},
	{domain.CICancelled, storagepb.CIConclusion_CI_CONCLUSION_CANCELLED},
	{domain.CISkipped, storagepb.CIConclusion_CI_CONCLUSION_SKIPPED},
	{domain.CITimedOut, storagepb.CIConclusion_CI_CONCLUSION_TIMED_OUT},
	{domain.CINeutral, storagepb.CIConclusion_CI_CONCLUSION_NEUTRAL},
	{domain.CIActionRequired, storagepb.CIConclusion_CI_CONCLUSION_ACTION_REQUIRED},
}

func encodeConclusion(c domain.CIConclusion) storagepb.CIConclusion {
	for _, e := range conclusions {
		if e.d == c {
			return e.p
		}
	}
	return storagepb.CIConclusion_CI_CONCLUSION_UNSPECIFIED
}

func decodeConclusion(c storagepb.CIConclusion) domain.CIConclusion {
	for _, e := range conclusions {
		if e.p == c {
			return e.d
		}
	}
	return domain.CINoConclusion
}

var phases = []struct {
	d domain.CIJobPhase
	p storagepb.CIJobPhase
}{
	{domain.CIPhaseWaiting, storagepb.CIJobPhase_CI_JOB_PHASE_WAITING},
	{domain.CIPhaseReady, storagepb.CIJobPhase_CI_JOB_PHASE_READY},
	{domain.CIPhaseAssigned, storagepb.CIJobPhase_CI_JOB_PHASE_ASSIGNED},
	{domain.CIPhaseRunning, storagepb.CIJobPhase_CI_JOB_PHASE_RUNNING},
	{domain.CIPhaseEnded, storagepb.CIJobPhase_CI_JOB_PHASE_ENDED},
}

func encodePhase(p domain.CIJobPhase) (storagepb.CIJobPhase, error) {
	for _, e := range phases {
		if e.d == p {
			return e.p, nil
		}
	}
	return 0, fmt.Errorf("invalid job phase %q", p)
}

func decodePhase(p storagepb.CIJobPhase) domain.CIJobPhase {
	for _, e := range phases {
		if e.p == p {
			return e.d
		}
	}
	return domain.CIPhaseWaiting
}

var isolations = []struct {
	d domain.CIIsolation
	p storagepb.CIIsolation
}{
	{domain.CIIsolationVM, storagepb.CIIsolation_CI_ISOLATION_VM},
	{domain.CIIsolationContainerSysbox, storagepb.CIIsolation_CI_ISOLATION_CONTAINER_SYSBOX},
	{domain.CIIsolationContainerPrivileged, storagepb.CIIsolation_CI_ISOLATION_CONTAINER_PRIVILEGED},
	{domain.CIIsolationContainerRootless, storagepb.CIIsolation_CI_ISOLATION_CONTAINER_ROOTLESS},
}

func encodeIsolation(i domain.CIIsolation) storagepb.CIIsolation {
	for _, e := range isolations {
		if e.d == i {
			return e.p
		}
	}
	return storagepb.CIIsolation_CI_ISOLATION_UNSPECIFIED
}

func decodeIsolation(i storagepb.CIIsolation) domain.CIIsolation {
	for _, e := range isolations {
		if e.p == i {
			return e.d
		}
	}
	return domain.CIIsolationNone
}

var stepStates = []struct {
	d domain.CIStepState
	p storagepb.CIStepState
}{
	{domain.CIStepPending, storagepb.CIStepState_CI_STEP_STATE_PENDING},
	{domain.CIStepInProgress, storagepb.CIStepState_CI_STEP_STATE_IN_PROGRESS},
	{domain.CIStepCompleted, storagepb.CIStepState_CI_STEP_STATE_COMPLETED},
}

func encodeStepState(s domain.CIStepState) storagepb.CIStepState {
	for _, e := range stepStates {
		if e.d == s {
			return e.p
		}
	}
	return storagepb.CIStepState_CI_STEP_STATE_UNSPECIFIED
}

func decodeStepState(s storagepb.CIStepState) domain.CIStepState {
	for _, e := range stepStates {
		if e.p == s {
			return e.d
		}
	}
	return domain.CIStepPending
}

var cancelReasons = []struct {
	d domain.CICancelReason
	p storagepb.CICancelReason
}{
	{domain.CICancelUser, storagepb.CICancelReason_CI_CANCEL_REASON_USER},
	{domain.CICancelFailFast, storagepb.CICancelReason_CI_CANCEL_REASON_FAIL_FAST},
	{domain.CICancelTimeout, storagepb.CICancelReason_CI_CANCEL_REASON_TIMEOUT},
}

func encodeCancelReason(r domain.CICancelReason) storagepb.CICancelReason {
	for _, e := range cancelReasons {
		if e.d == r {
			return e.p
		}
	}
	return storagepb.CICancelReason_CI_CANCEL_REASON_UNSPECIFIED
}

func decodeCancelReason(r storagepb.CICancelReason) domain.CICancelReason {
	for _, e := range cancelReasons {
		if e.p == r {
			return e.d
		}
	}
	return domain.CICancelNone
}

func encodeRun(r domain.CIRun) ([]byte, error) {
	if r.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	return mustMarshal(&storagepb.CIRun{
		Repo: r.Repo.String(), Id: r.ID, Number: r.Number, Attempt: r.Attempt,
		WorkflowPath: r.WorkflowPath, WorkflowName: r.WorkflowName, Name: r.Name, Title: r.Title,
		Event: r.Event, Ref: r.Ref, Sha: r.Sha, HeadSha: r.HeadSha, PullNumber: r.PullNumber, Actor: r.Actor,
		Status: encodeStatus(r.Status), Conclusion: encodeConclusion(r.Conclusion), Error: r.Error,
		CreatedAt: encodeTime(r.CreatedAt), StartedAt: encodeTime(r.StartedAt), CompletedAt: encodeTime(r.CompletedAt),
		CancelRequested: r.CancelRequested, CancelRequestedAt: encodeTime(r.CancelRequestedAt), Trusted: r.Trusted,
		TrustPolicy: r.TrustPolicy, Concurrency: encodeConcurrency(r.Concurrency),
	}), nil
}

func decodeRun(item kv.Item, repo domain.RepoName) (domain.CIRun, error) {
	var pb storagepb.CIRun
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.CIRun{}, fmt.Errorf("decode run: %w", err)
	}
	name := pb.GetName()
	if name == "" {
		name = pb.GetWorkflowName() // stored before the field existed
	}
	return domain.CIRun{
		Repo: repo, ID: pb.GetId(), Number: pb.GetNumber(), Attempt: pb.GetAttempt(),
		WorkflowPath: pb.GetWorkflowPath(), WorkflowName: pb.GetWorkflowName(), Name: name, Title: pb.GetTitle(),
		Event: pb.GetEvent(), Ref: pb.GetRef(), Sha: pb.GetSha(), HeadSha: pb.GetHeadSha(), PullNumber: pb.GetPullNumber(), Actor: pb.GetActor(),
		Status: decodeStatus(pb.GetStatus()), Conclusion: decodeConclusion(pb.GetConclusion()), Error: pb.GetError(),
		CreatedAt: decodeTime(pb.GetCreatedAt()), StartedAt: decodeTime(pb.GetStartedAt()), CompletedAt: decodeTime(pb.GetCompletedAt()),
		CancelRequested: pb.GetCancelRequested(), CancelRequestedAt: decodeTime(pb.GetCancelRequestedAt()),
		Trusted: pb.GetTrusted(), TrustPolicy: pb.GetTrustPolicy(), Concurrency: decodeConcurrency(pb.GetConcurrency()), Version: item.Version,
	}, nil
}

// encodeJob serializes a job for storage.
//
// repoID is the ID of the repository of the job, which readers name it by;
// the name of j is stored too, but not read.
//
//hexcheck:ignore suspicious-business-logic-in-adapter encodes a job as protobuf, rejecting an empty repository and omitting an absent token hash
func encodeJob(j domain.CIJob, repoID domain.RepoID) ([]byte, error) {
	if j.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if repoID == "" {
		return nil, fmt.Errorf("%w: job %s of %s bound to no repository ID", domain.ErrInvalid, j.ID, j.Repo)
	}
	phase, err := encodePhase(j.Phase)
	if err != nil {
		return nil, err
	}
	steps := make([]*storagepb.CIStep, 0, len(j.Steps))
	for _, s := range j.Steps {
		steps = append(steps, &storagepb.CIStep{
			Number: s.Number, Name: s.Name, State: encodeStepState(s.State), Conclusion: encodeConclusion(s.Conclusion),
			StartedAt: encodeTime(s.StartedAt), CompletedAt: encodeTime(s.CompletedAt),
			LogStart: s.LogStart, HasLines: s.HasLines, Outcome: encodeConclusion(s.Outcome),
		})
	}
	pb := &storagepb.CIJob{
		Id: j.ID, RunId: j.RunID, Attempt: j.Attempt, RunAttempt: j.RunAttempt, Repo: j.Repo.String(),
		Key: j.Key, Name: j.Name, Phase: phase, Conclusion: encodeConclusion(j.Conclusion), Error: j.Error,
		Labels: j.Labels, Needs: j.Needs, RunnerId: j.RunnerID, RunnerName: j.RunnerName,
		Isolation: encodeIsolation(j.Isolation), Steps: steps,
		CreatedAt: encodeTime(j.CreatedAt), StartedAt: encodeTime(j.StartedAt), CompletedAt: encodeTime(j.CompletedAt),
		Index: int32(j.Index), Combo: int32(j.Combo), MatrixJson: j.MatrixJSON, ComboTotal: int32(j.ComboTotal), //nolint:gosec // bounded by the 256 job limit
		TimeoutMinutes: j.TimeoutMinutes, FailFast: j.FailFast, ContinueOnError: j.ContinueOnError, MaxParallel: int32(j.MaxParallel), //nolint:gosec // validated at planning
		Outputs: j.Outputs, ReadyAt: encodeTime(j.ReadyAt), AssignedAt: encodeTime(j.AssignedAt),
		AckedAt: encodeTime(j.AckedAt), AssignCancels: int32(j.AssignCancels), //nolint:gosec // at most 3
		TokenValidUntil: encodeTime(j.TokenValidUntil), CancelReason: encodeCancelReason(j.CancelReason), CancelMessage: j.CancelMessage,
		CancelRequestedAt: encodeTime(j.CancelRequestedAt), Planned: j.Planned, Environment: j.Environment, Permissions: j.Permissions,
		Concurrency: encodeConcurrency(j.Concurrency), Scope: j.Scope, CallId: j.CallID, Call: encodeCall(j.Call),
		Deps: encodeDepsJob(j.Deps), RepoId: string(repoID),
	}
	if j.HasToken() {
		pb.TokenHash = j.TokenHash[:]
	}
	return mustMarshal(pb), nil
}

// decodeJob decodes a job record and names its repository by its current
// name (names). A job whose repository no longer exists is
// domain.ErrNotFound.
func decodeJob(ctx context.Context, names *scopeNames, item kv.Item) (domain.CIJob, error) {
	j, repoID, err := decodeJobRecord(item)
	if err != nil {
		return domain.CIJob{}, err
	}
	if j.Repo, err = names.of(ctx, repoID); err != nil {
		return domain.CIJob{}, err
	}
	return j, nil
}

// decodeJobRecord decodes a job record without naming its repository: the
// job's Repo is left empty, and the ID of its repository is returned, and set
// as the job's RepoID.
func decodeJobRecord(item kv.Item) (domain.CIJob, domain.RepoID, error) {
	var pb storagepb.CIJob
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.CIJob{}, "", fmt.Errorf("decode job: %w", err)
	}
	j := domain.CIJob{
		ID: pb.GetId(), RunID: pb.GetRunId(), Attempt: pb.GetAttempt(), RunAttempt: pb.GetRunAttempt(),
		Key: pb.GetKey(), Name: pb.GetName(), Phase: decodePhase(pb.GetPhase()), Conclusion: decodeConclusion(pb.GetConclusion()),
		Error: pb.GetError(), Labels: pb.GetLabels(), Needs: pb.GetNeeds(), RunnerID: pb.GetRunnerId(), RunnerName: pb.GetRunnerName(),
		Isolation: decodeIsolation(pb.GetIsolation()),
		CreatedAt: decodeTime(pb.GetCreatedAt()), StartedAt: decodeTime(pb.GetStartedAt()), CompletedAt: decodeTime(pb.GetCompletedAt()),
		Index: int(pb.GetIndex()), Combo: int(pb.GetCombo()), Planned: pb.GetPlanned(), MatrixJSON: pb.GetMatrixJson(), ContextsJSON: pb.GetContextsJson(),
		ComboTotal: int(pb.GetComboTotal()), TimeoutMinutes: pb.GetTimeoutMinutes(), FailFast: pb.GetFailFast(), ContinueOnError: pb.GetContinueOnError(),
		MaxParallel: int(pb.GetMaxParallel()), Outputs: pb.GetOutputs(),
		TokenValidUntil: decodeTime(pb.GetTokenValidUntil()), ReadyAt: decodeTime(pb.GetReadyAt()),
		AssignedAt: decodeTime(pb.GetAssignedAt()), AckedAt: decodeTime(pb.GetAckedAt()), AssignCancels: int(pb.GetAssignCancels()),
		CancelMessage: pb.GetCancelMessage(), CancelRequestedAt: decodeTime(pb.GetCancelRequestedAt()),
		Environment: pb.GetEnvironment(), Permissions: pb.GetPermissions(), Concurrency: decodeConcurrency(pb.GetConcurrency()), Version: item.Version,
		Scope: pb.GetScope(), CallID: pb.GetCallId(), Call: decodeCall(pb.GetCall()), Deps: decodeDepsJob(pb.GetDeps()),
	}
	j.CancelReason = decodeCancelReason(pb.GetCancelReason())
	copy(j.TokenHash[:], pb.GetTokenHash())
	for _, s := range pb.GetSteps() {
		j.Steps = append(j.Steps, domain.CIStep{
			Number: s.GetNumber(), Name: s.GetName(), State: decodeStepState(s.GetState()), Conclusion: decodeConclusion(s.GetConclusion()),
			StartedAt: decodeTime(s.GetStartedAt()), CompletedAt: decodeTime(s.GetCompletedAt()),
			LogStart: s.GetLogStart(), HasLines: s.GetHasLines(), Outcome: decodeConclusion(s.GetOutcome()),
		})
	}
	j.RepoID = domain.RepoID(pb.GetRepoId())
	return j, j.RepoID, nil
}

// decodeJobWithContexts reads both parts from the same snapshot, names being
// over that snapshot too. The inline field is retained only as a fallback for
// records written before the split.
func decodeJobWithContexts(ctx context.Context, snap *kv.Snapshot, names *scopeNames, item kv.Item) (domain.CIJob, error) {
	j, err := decodeJob(ctx, names, item)
	if err != nil {
		return domain.CIJob{}, err
	}
	if contexts, ok := snap.Get(ctx, jobContextsKey(j.RunID, j.RunAttempt, j.ID)); ok {
		j.ContextsJSON = string(contexts.Value)
	}
	return j, nil
}

func encodeCheck(c domain.CICheck) []byte {
	return mustMarshal(&storagepb.CICheck{
		Id: c.ID, Repo: c.Repo.String(), Sha: c.Sha, Name: c.Name, Status: encodeStatus(c.Status),
		Conclusion: encodeConclusion(c.Conclusion), RunId: c.RunID, JobId: c.JobID, Attempt: c.Attempt,
		WorkflowName: c.WorkflowName, CreatedAt: encodeTime(c.CreatedAt), StartedAt: encodeTime(c.StartedAt),
		CompletedAt: encodeTime(c.CompletedAt),
	})
}

func decodeCheck(item kv.Item, repo domain.RepoName) (domain.CICheck, error) {
	var pb storagepb.CICheck
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.CICheck{}, fmt.Errorf("decode check: %w", err)
	}
	return domain.CICheck{
		ID: pb.GetId(), Repo: repo, Sha: pb.GetSha(), Name: pb.GetName(), Status: decodeStatus(pb.GetStatus()),
		Conclusion: decodeConclusion(pb.GetConclusion()), RunID: pb.GetRunId(), JobID: pb.GetJobId(), Attempt: pb.GetAttempt(),
		WorkflowName: pb.GetWorkflowName(), CreatedAt: decodeTime(pb.GetCreatedAt()), StartedAt: decodeTime(pb.GetStartedAt()),
		CompletedAt: decodeTime(pb.GetCompletedAt()), Version: item.Version,
	}, nil
}

func encodeRunner(r domain.CIRunner) []byte {
	return mustMarshal(&storagepb.CIRunner{
		Id: r.ID, Name: r.Name, Labels: r.Labels, Kinds: r.Kinds, Isolation: encodeIsolation(r.Isolation), Version: r.Version,
		Arch: r.Arch, Os: r.OS, RegisteredAt: encodeTime(r.RegisteredAt), TokenHash: r.TokenHash[:], Priority: int32(r.Priority),
	})
}

func decodeRunner(val []byte) (domain.CIRunner, error) {
	var pb storagepb.CIRunner
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.CIRunner{}, fmt.Errorf("decode runner: %w", err)
	}
	r := domain.CIRunner{
		ID: pb.GetId(), Name: pb.GetName(), Labels: pb.GetLabels(), Kinds: pb.GetKinds(), Isolation: decodeIsolation(pb.GetIsolation()),
		Priority: int(pb.GetPriority()), Version: pb.GetVersion(), Arch: pb.GetArch(), OS: pb.GetOs(), RegisteredAt: decodeTime(pb.GetRegisteredAt()),
	}
	copy(r.TokenHash[:], pb.GetTokenHash())
	return r, nil
}

// --- writes ---

// stage adds the preconditions and writes of one record to the batch.
func stage(b *kv.Batch, key, val []byte, version uint64) {
	if version == 0 {
		b.RequireAbsent(key)
	} else {
		b.RequireVersion(key, version)
	}
	b.Put(key, val)
}

// runIndexes stages the open-run index of the run, whose repository has
// scope sc.
func runIndexes(b *kv.Batch, r domain.CIRun, sc repoScope) {
	if r.Status == domain.CICompleted {
		b.Delete(openKey(r.ID))
		return
	}
	b.Put(openKey(r.ID), []byte(sc))
}

// jobIndexes stages the ready, active and token indexes of the job. old is
// the job as stored before, if any: its token index goes when the token
// changed.
func (c *CI) jobIndexes(b *kv.Batch, j domain.CIJob, old *domain.CIJob) {
	ref := jobRef(j.RunID, j.RunAttempt, j.ID)
	if j.Phase == domain.CIPhaseReady {
		b.Put(readyKey(j.ReadyAt, ref), nil)
	} else {
		b.Delete(readyKey(j.ReadyAt, ref))
	}
	if old != nil && old.Phase == domain.CIPhaseReady && (j.Phase != domain.CIPhaseReady || !old.ReadyAt.Equal(j.ReadyAt)) {
		b.Delete(readyKey(old.ReadyAt, ref))
	}
	if j.Active() {
		b.Put(activeKey(ref), nil)
	} else {
		b.Delete(activeKey(ref))
	}
	if old != nil && old.HasToken() && old.TokenHash != j.TokenHash {
		b.Delete(jobTokenKey(old.TokenHash))
	}
	if j.HasToken() {
		b.Put(jobTokenKey(j.TokenHash), []byte(ref))
	}
}

// guardAuthorizedRepo checks the ID of the record guarded by this batch.
func (c *CI) guardAuthorizedRepo(ctx context.Context, b *kv.Batch, repo domain.RepoName, id domain.RepoID) (repoScope, error) {
	return guardRepoIDScope(ctx, c.db, b, repo, id)
}

// stageRecords stages the writes of w, under the scopes of scopes, all of
// them pinned to w.RepoID (repoPin.check): a repository of another ID is
// domain.ErrNotFound. guarded collects the repositories that need guarding,
// which the caller guards through scopes, on the records the scopes were read
// from. Every repository that w names is read through scopes, so that the
// caller fences the batch on all of them (repoScopes.fence): a repository
// being deleted is domain.ErrNotFound, and no write, not even of a job stored
// already, lands between the chunks of Store.Delete.
func (c *CI) stageRecords(ctx context.Context, b *kv.Batch, scopes *repoScopes, w ports.CIWrite, pin repoPin) (map[domain.RepoName]bool, error) {
	guarded := map[domain.RepoName]bool{}
	if err := stageRuns(ctx, b, scopes, w.Runs, guarded); err != nil {
		return nil, err
	}
	if err := c.stageJobs(ctx, b, scopes, w.Jobs, w.RepoID, guarded); err != nil {
		return nil, err
	}
	if err := c.stageRepoTokens(ctx, b, scopes, w, guarded); err != nil {
		return nil, err
	}
	if err := c.stageAnnotations(ctx, b, scopes, w, guarded); err != nil {
		return nil, err
	}
	if err := c.stageChecks(ctx, b, scopes, w.Checks, guarded); err != nil {
		return nil, err
	}
	if err := pin.check(scopes); err != nil {
		return nil, err
	}
	return guarded, nil
}

func stageRuns(ctx context.Context, b *kv.Batch, scopes *repoScopes, runs []domain.CIRun, guarded map[domain.RepoName]bool) error {
	for _, r := range runs {
		val, err := encodeRun(r)
		if err != nil {
			return err
		}
		sc, err := scopes.scope(ctx, r.Repo)
		if err != nil {
			return err
		}
		stage(b, runKey(sc, r.ID), val, r.Version)
		runIndexes(b, r, sc)
		if r.Version == 0 {
			guarded[r.Repo] = true
		}
	}
	return nil
}

func (c *CI) stageJobs(ctx context.Context, b *kv.Batch, scopes *repoScopes, jobs []domain.CIJob, pin domain.RepoID, guarded map[domain.RepoName]bool) error {
	for _, j := range jobs {
		// A job read with the ID of its repository (CIJob.RepoID) is of that
		// repository only: the write of another one never moves it.
		if j.RepoID != "" && j.RepoID != pin {
			return fmt.Errorf("job %s of %q: %w: of another repository than the write", j.ID, j.Repo, domain.ErrNotFound)
		}
		if err := scopes.read(ctx, j.Repo, j.Version == 0); err != nil {
			return err
		}
		if s, ok := scopes.got[j.Repo]; ok && s.id != pin {
			return fmt.Errorf("job %s of %q: %w: the repository was replaced", j.ID, j.Repo, domain.ErrNotFound)
		}
		key := jobKey(j.RunID, j.RunAttempt, j.ID)
		var old *domain.CIJob
		var oldRepoID domain.RepoID
		if j.Version != 0 {
			item, ok := c.db.Get(ctx, key)
			if !ok {
				return domain.ErrConflict
			}
			if o, id, err := decodeJobRecord(item); err == nil {
				old, oldRepoID = &o, id
			}
		}
		if oldRepoID != "" && oldRepoID != pin {
			return fmt.Errorf("job %s of %q: %w: stored for another repository than the write", j.ID, j.Repo, domain.ErrNotFound)
		}
		repoID, err := jobRepoID(scopes, j, oldRepoID)
		if err != nil {
			return err
		}
		val, err := encodeJob(j, repoID)
		if err != nil {
			return err
		}
		// Compare the separate value, not the legacy inline field: an old
		// record must materialize contexts before encodeJob drops that field.
		contextsKey := jobContextsKey(j.RunID, j.RunAttempt, j.ID)
		if contexts, ok := c.db.Get(ctx, contextsKey); !ok || string(contexts.Value) != j.ContextsJSON {
			b.Put(contextsKey, []byte(j.ContextsJSON))
		}
		stage(b, key, val, j.Version)
		c.jobIndexes(b, j, old)
		if j.Version == 0 {
			guarded[j.Repo] = true
		}
	}
	return nil
}

// jobRepoID is the ID of the repository a write of j binds it to: that of
// the repository its name resolved to (scopes), or, when that repository is
// gone, the one stored with the job (oldRepoID); domain.ErrNotFound when
// neither is known. stageJobs has already required both, when present, to be
// the ID the write is pinned to, so they never differ here: a stored job never
// moves to a repository created again under the name, nor to a renamed one.
func jobRepoID(scopes *repoScopes, j domain.CIJob, oldRepoID domain.RepoID) (domain.RepoID, error) {
	id := oldRepoID
	if s, ok := scopes.got[j.Repo]; ok {
		id = s.id
	}
	if id == "" {
		return "", domain.ErrNotFound // a stored job of a repository gone
	}
	return id, nil
}

func (c *CI) stageChecks(ctx context.Context, b *kv.Batch, scopes *repoScopes, checks []domain.CICheck, guarded map[domain.RepoName]bool) error {
	// Checks are derived from the jobs, written in the same batch and under
	// the lock of their run: they are upserted, whatever they held. The key
	// names the scope read above, so the batch still fails once that
	// repository is deleted: a new check guards it, like a new run or job,
	// and a stored one is required at the version read, which Delete changes
	// by deleting it. Neither lands under the ID of a deleted repository, and
	// rewriting a stored check does not rewrite the repository record, which
	// would make the concurrent writes of the checks of other runs conflict.
	for _, ck := range checks {
		sc, err := scopes.scope(ctx, ck.Repo)
		if err != nil {
			return err
		}
		key := checkKey(sc, ck.Sha, ck.ID)
		if item, ok := c.db.Get(ctx, key); ok {
			b.RequireVersion(key, item.Version)
		} else {
			guarded[ck.Repo] = true
		}
		b.Put(key, encodeCheck(ck))
	}
	return nil
}

// applyTries bounds the attempts of Apply: one more per metadata write to a
// guarded repository that got in between the staging and the batch.
const applyTries = 8

// Apply writes the records in one batch. A record of a repository that does
// not exist is domain.ErrNotFound: its keys are named by the repository's ID.
//
// The batch is pinned to w.RepoID: every attempt reads the repositories again
// and requires those of the records to have that ID (repoPin), and a
// conflict after which one of them has another ID, or none, is
// domain.ErrNotFound. A repository deleted and created again under its name,
// before the first attempt or between two, never receives the records.
//
// The batch guards each repository on the record its scope was read from
// (repoScopes), so a metadata write to the repository in between (activity,
// settings) fails it. After a conflict Apply stages the batch again from w and
// retries when, read again, every guarded repository has the ID read, at
// least one of them has a new version, and every run and job of w is still at
// the version w gives it. So a run or job written meanwhile is
// domain.ErrConflict at once. The conflict is not otherwise attributed: the
// other preconditions (a token that must be absent, a stored check at the
// version read) are staged again with every attempt, so a token key taken
// meanwhile fails each attempt and ends in domain.ErrConflict too, and so does
// a repository whose record moves on every attempt.
func (c *CI) Apply(ctx context.Context, w ports.CIWrite) (uint64, error) {
	return c.applyWith(ctx, w, c.db.Apply)
}

func (c *CI) applyWith(ctx context.Context, w ports.CIWrite, apply func(context.Context, *kv.Batch) (uint64, error)) (uint64, error) {
	if w.RepoID == "" {
		return 0, fmt.Errorf("%w: CI write bound to no repository ID", domain.ErrInvalid)
	}
	pin := newRepoPin(w)
	for range applyTries {
		var b kv.Batch
		scopes := newRepoScopes(c.db)
		guarded, err := c.stageRecords(ctx, &b, scopes, w, pin)
		if err != nil {
			return 0, err
		}
		for repo := range guarded {
			if err := scopes.guard(ctx, &b, repo); err != nil {
				return 0, err
			}
		}
		scopes.fence(&b)
		v, err := apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			if scopes.fenced(ctx) || !pin.still(ctx, c.db, scopes) {
				return 0, domain.ErrNotFound // being deleted, or replaced
			}
			// Retry only a guarded record that moved under the same ID, with
			// the runs and jobs of w intact; see above.
			if scopes.onlyRecordsMoved(ctx, guarded) && c.recordVersionsHold(ctx, scopes, w) {
				continue
			}
			return 0, domain.ErrConflict
		}
		if err != nil {
			return 0, fmt.Errorf("write CI records: %w", err)
		}
		return v, nil
	}
	return 0, domain.ErrConflict
}

// repoPin is the repository ID a CI write is pinned to (CIWrite.RepoID), and
// the repositories it names only through repository tokens bound to an ID of
// their own (an action archive of another repository): those are held to the
// token's ID by stageRepoTokens, not to the pin. Every other repository the
// write reads, those read through another record (the run of a resolution)
// included, must have the pinned ID.
type repoPin struct {
	id     domain.RepoID
	exempt map[domain.RepoName]bool
}

func newRepoPin(w ports.CIWrite) repoPin {
	own := map[domain.RepoName]bool{}
	for _, r := range w.Runs {
		own[r.Repo] = true
	}
	for _, j := range w.Jobs {
		own[j.Repo] = true
	}
	for _, ck := range w.Checks {
		own[ck.Repo] = true
	}
	for _, a := range w.Annotations {
		own[a.Repo] = true
	}
	exempt := map[domain.RepoName]bool{}
	for _, t := range w.RepoTokens {
		if t.RepoID == "" || t.RepoID == w.RepoID {
			own[t.Repo] = true
		} else {
			exempt[t.Repo] = true
		}
	}
	for repo := range own {
		delete(exempt, repo)
	}
	return repoPin{id: w.RepoID, exempt: exempt}
}

// binds tells whether repo must have the pinned ID.
func (p repoPin) binds(repo domain.RepoName) bool { return !p.exempt[repo] }

// check requires every repository read so far through scopes that the pin
// binds to have the pinned ID: domain.ErrNotFound otherwise.
func (p repoPin) check(scopes *repoScopes) error {
	for repo, s := range scopes.got {
		if p.binds(repo) && s.id != p.id {
			return fmt.Errorf("CI write of %q: %w: the repository was replaced", repo, domain.ErrNotFound)
		}
	}
	return nil
}

// still tells, after a batch failed, whether every repository read for it
// that the pin binds (the same ones as check) still has the pinned ID: false
// once one was deleted, or created again under its name.
func (p repoPin) still(ctx context.Context, db *kv.DB, scopes *repoScopes) bool {
	for repo := range scopes.got {
		if !p.binds(repo) {
			continue
		}
		item, ok := db.Get(ctx, repoKey(repo))
		if !ok {
			return false
		}
		rec, err := decodeRepo(item.Value)
		if err != nil || rec.ID != p.id {
			return false
		}
	}
	return true
}

// recordVersionsHold tells whether every run and job of w is still at the
// version w gives it (absent for version 0), under the scopes of scopes: a
// conflict on one of them is not retried by Apply.
func (c *CI) recordVersionsHold(ctx context.Context, scopes *repoScopes, w ports.CIWrite) bool {
	snap := c.db.Snapshot(ctx)
	at := func(key []byte, version uint64) bool {
		item, ok := snap.Get(ctx, key)
		if version == 0 {
			return !ok
		}
		return ok && item.Version == version
	}
	for _, r := range w.Runs {
		s, ok := scopes.got[r.Repo]
		if !ok || !at(runKey(s.sc, r.ID), r.Version) {
			return false
		}
	}
	for _, j := range w.Jobs {
		if !at(jobKey(j.RunID, j.RunAttempt, j.ID), j.Version) {
			return false
		}
	}
	return true
}

func (c *CI) readSeq(ctx context.Context, key []byte) (last int64, item kv.Item, ok bool, err error) {
	item, ok = c.db.Get(ctx, key)
	if !ok {
		return 0, kv.Item{}, false, nil
	}
	var seq storagepb.Sequence
	if err := proto.Unmarshal(item.Value, &seq); err != nil {
		return 0, kv.Item{}, false, fmt.Errorf("decode sequence %s: %w", key, err)
	}
	return seq.GetLast(), item, true, nil
}

func stageSeq(b *kv.Batch, key []byte, item kv.Item, ok bool, last int64) {
	if ok {
		b.RequireVersion(key, item.Version)
	} else {
		b.RequireAbsent(key)
	}
	b.Put(key, mustMarshal(&storagepb.Sequence{Last: last}))
}

const createRunTries = 20

// CreateRun takes the next run id and number and stores the draft. The batch
// requires the workflow's disabled key absent, so a disable that races the
// caller's check fails the batch and is reported as domain.ErrWorkflowDisabled.
// Every attempt reads the repository again and requires it to be repoID, on
// the record the batch guards: a repository replaced under its name, before
// the first attempt or between two, is domain.ErrNotFound.
//
//hexcheck:ignore suspicious-business-logic-in-adapter atomic precondition only: maps a conflict on the disabled-workflow key to its domain error; the usecase decides
func (c *CI) CreateRun(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, workflowPath string, build func(id, number int64) ports.CIRunDraft) (ports.CIRunDraft, error) {
	for range createRunTries {
		scopes := newRepoScopes(c.db)
		sc, err := scopes.scope(ctx, repo)
		if err != nil {
			return ports.CIRunDraft{}, err
		}
		// The caller read the workflow of repoID: the run never goes to a
		// repository created again under the name.
		if repoID == "" || scopes.got[repo].id != repoID {
			return ports.CIRunDraft{}, domain.ErrNotFound
		}
		offKey := workflowOffKey(sc, workflowPath)
		lastID, idItem, idOK, err := c.readSeq(ctx, []byte(runSeqKey))
		if err != nil {
			return ports.CIRunDraft{}, err
		}
		numKey := runNumKey(sc, workflowPath)
		lastNum, numItem, numOK, err := c.readSeq(ctx, numKey)
		if err != nil {
			return ports.CIRunDraft{}, err
		}
		draft := build(lastID+1, lastNum+1)
		var b kv.Batch
		stageSeq(&b, []byte(runSeqKey), idItem, idOK, lastID+1)
		stageSeq(&b, numKey, numItem, numOK, lastNum+1)
		w := ports.CIWrite{RepoID: repoID, Runs: []domain.CIRun{draft.Run}, Jobs: draft.Jobs, Checks: draft.Checks}
		guarded, err := c.stageRecords(ctx, &b, scopes, w, newRepoPin(w))
		if err != nil {
			return ports.CIRunDraft{}, err
		}
		src := mustMarshal(&storagepb.CIRunSource{
			RunId: draft.Run.ID, Repo: repo.String(), RepoId: string(repoID), WorkflowYaml: draft.Source.WorkflowYAML, GithubJson: draft.Source.GithubJSON,
			PusherKind: string(draft.Source.Pusher.Kind), PusherTokenId: draft.Source.Pusher.TokenID,
		})
		b.RequireAbsent(runSrcKey(draft.Run.ID))
		b.Put(runSrcKey(draft.Run.ID), src)
		b.RequireAbsent(offKey)
		for r := range guarded {
			if err := scopes.guard(ctx, &b, r); err != nil {
				return ports.CIRunDraft{}, err
			}
		}
		scopes.fence(&b)
		v, err := c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			if scopes.fenced(ctx) {
				return ports.CIRunDraft{}, domain.ErrNotFound // being deleted
			}
			// Translate a failed disabled-workflow precondition; other conflicts retry.
			if _, off := c.db.Get(ctx, offKey); off {
				return ports.CIRunDraft{}, domain.ErrWorkflowDisabled
			}
			continue
		}
		if err != nil {
			return ports.CIRunDraft{}, fmt.Errorf("create run of %q: %w", repo, err)
		}
		return draftAt(draft, v), nil
	}
	return ports.CIRunDraft{}, fmt.Errorf("create run of %q: %w", repo, domain.ErrConflict)
}

// draftAt gives every record of the stored draft the version of its batch.
func draftAt(draft ports.CIRunDraft, v uint64) ports.CIRunDraft {
	draft.Run.Version = v
	for i := range draft.Jobs {
		draft.Jobs[i].Version = v
	}
	for i := range draft.Checks {
		draft.Checks[i].Version = v
	}
	return draft
}

// --- reads ---

// liveScopeOf returns the scope of the repository of ID id and its current
// name, read from its ID reservation (nameOfScope) in snap: the reads of the
// records of one repository go by its ID, never through a name. An ID no
// repository has (unknown, deleted, even when its name was taken again) or
// that of a repository being deleted (fenced) is domain.ErrNotFound.
func liveScopeOf(ctx context.Context, snap *kv.Snapshot, id domain.RepoID) (repoScope, domain.RepoName, error) {
	if !validRepoID(id) {
		return "", domain.RepoName{}, domain.ErrNotFound
	}
	sc := scopeOf(id)
	if repoFenced(ctx, snap, sc) {
		return "", domain.RepoName{}, domain.ErrNotFound
	}
	name, err := nameOfScope(ctx, snap, sc)
	if err != nil {
		return "", domain.RepoName{}, err
	}
	return sc, name, nil
}

// GetRun reads run/<scope>/<id> of the repository of ID repoID, named by its
// current name.
func (c *CI) GetRun(ctx context.Context, repoID domain.RepoID, id int64) (domain.CIRun, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, err := liveScopeOf(ctx, snap, repoID)
	if err != nil {
		return domain.CIRun{}, err
	}
	item, ok := snap.Get(ctx, runKey(sc, id))
	if !ok || id < 1 {
		return domain.CIRun{}, domain.ErrNotFound
	}
	return decodeRun(item, repo)
}

// GetRunSource reads runsrc/<id>, and names the repository of the run by its
// current name, read from the ID the source stores (nameOfScope). A source
// whose repository no longer exists is domain.ErrNotFound, like its run.
func (c *CI) GetRunSource(ctx context.Context, runID int64) (domain.CIRunSource, error) {
	snap := c.db.Snapshot(ctx)
	item, ok := snap.Get(ctx, runSrcKey(runID))
	if !ok || runID < 1 {
		return domain.CIRunSource{}, domain.ErrNotFound
	}
	var pb storagepb.CIRunSource
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.CIRunSource{}, fmt.Errorf("decode run source: %w", err)
	}
	id := domain.RepoID(pb.GetRepoId())
	repo, err := newScopeNames(snap).of(ctx, id)
	if err != nil {
		return domain.CIRunSource{}, err
	}
	return domain.CIRunSource{
		RunID: pb.GetRunId(), Repo: repo, RepoID: id, WorkflowYAML: pb.GetWorkflowYaml(), GithubJSON: pb.GetGithubJson(),
		Pusher: domain.CIPusher{Kind: domain.CIPusherKind(pb.GetPusherKind()), TokenID: pb.GetPusherTokenId()},
	}, nil
}

// ListRuns returns the runs of the repository of ID id, newest first.
func (c *CI) ListRuns(ctx context.Context, id domain.RepoID, before int64, limit int) ([]domain.CIRun, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, err := liveScopeOf(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	start := []byte(runsPrefix(sc))
	end := []byte(runPrefix + string(sc) + "0") // '/' + 1
	if before > 0 {
		end = runKey(sc, before)
	}
	// The snapshot iterates in key order only: keep the last limit items in a
	// ring and decode only those, so the cost of a page does not grow with the
	// decoded history of the repository.
	type entry struct {
		key  []byte
		item kv.Item
	}
	var ring []entry
	next := 0
	for key, item := range snap.Range(ctx, start, end) {
		if limit <= 0 || len(ring) < limit {
			ring = append(ring, entry{key, item})
			continue
		}
		ring[next] = entry{key, item}
		next = (next + 1) % limit
	}
	ordered := append(ring[next:len(ring):len(ring)], ring[:next]...)
	all := make([]domain.CIRun, 0, len(ordered))
	for i := len(ordered) - 1; i >= 0; i-- {
		r, err := decodeRun(ordered[i].item, repo)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", ordered[i].key, err)
		}
		all = append(all, r)
	}
	return all, nil
}

// RunIDs returns the ids of the runs of the repository of ID id.
func (c *CI) RunIDs(ctx context.Context, id domain.RepoID) ([]int64, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, err := liveScopeOf(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	var ids []int64
	prefix := runsPrefix(sc)
	for key := range snap.Prefix(ctx, []byte(prefix)) {
		id, err := strconv.ParseInt(strings.TrimPrefix(string(key), prefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// ListOpenRuns returns the runs that have not completed. The ciopen/ index
// names the scope of the repository of a run in its value; the run is read
// under that scope in the same snapshot, and skipped when no repository has
// that ID any more (its reservation, repoIDKey, is gone) or the value names
// no scope (an entry left under a name by a build before the re-key).
func (c *CI) ListOpenRuns(ctx context.Context) ([]domain.CIRun, error) {
	snap := c.db.Snapshot(ctx)
	names := newScopeNames(snap)
	var out []domain.CIRun
	for key, item := range snap.Prefix(ctx, []byte(openPrefix)) {
		id, err := strconv.ParseInt(strings.TrimPrefix(string(key), openPrefix), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		sc, ok := parseScope(string(item.Value))
		if !ok {
			continue // left under a name: no scope to read the run under
		}
		repo, err := names.of(ctx, sc.id())
		if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalid) {
			continue // the repository is gone, or its reservation names none
		}
		if err != nil {
			return nil, err
		}
		it, ok := snap.Get(ctx, runKey(sc, id))
		if !ok {
			continue
		}
		r, err := decodeRun(it, repo)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// GetJob reads one job record. A job whose repository no longer exists is
// domain.ErrNotFound.
func (c *CI) GetJob(ctx context.Context, runID int64, runAttempt int32, jobID string) (domain.CIJob, error) {
	snap := c.db.Snapshot(ctx)
	item, ok := snap.Get(ctx, jobKey(runID, runAttempt, jobID))
	if !ok {
		return domain.CIJob{}, domain.ErrNotFound
	}
	return decodeJobWithContexts(ctx, snap, newScopeNames(snap), item)
}

// ListJobs returns the jobs of a run at an attempt, ordered by index then
// combination. A job whose repository no longer exists is skipped.
func (c *CI) ListJobs(ctx context.Context, runID int64, runAttempt int32) ([]domain.CIJob, error) {
	var out []domain.CIJob
	snap := c.db.Snapshot(ctx)
	names := newScopeNames(snap)
	for key, item := range snap.Prefix(ctx, []byte(jobAttemptPrefix(runID, runAttempt))) {
		j, err := decodeJobWithContexts(ctx, snap, names, item)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b domain.CIJob) int {
		if a.Index != b.Index {
			return a.Index - b.Index
		}
		return a.Combo - b.Combo
	})
	return out, nil
}

// jobByRef reads the job of key ref; a job missing, or whose repository no
// longer exists, is domain.ErrNotFound.
func (c *CI) jobByRef(snap *kv.Snapshot, ctx context.Context, names *scopeNames, ref string) (domain.CIJob, error) {
	item, ok := snap.Get(ctx, []byte(ref))
	if !ok {
		return domain.CIJob{}, domain.ErrNotFound
	}
	return decodeJobWithContexts(ctx, snap, names, item)
}

// FindJobByToken resolves the token index, then reads the job.
func (c *CI) FindJobByToken(ctx context.Context, hash domain.TokenHash, now time.Time) (domain.CIJob, error) {
	snap := c.db.Snapshot(ctx)
	idx, ok := snap.Get(ctx, jobTokenKey(hash))
	if !ok {
		return domain.CIJob{}, domain.ErrNotFound
	}
	j, err := c.jobByRef(snap, ctx, newScopeNames(snap), string(idx.Value))
	if err != nil {
		return domain.CIJob{}, err
	}
	if j.TokenHash != hash || (!j.TokenValidUntil.IsZero() && !now.Before(j.TokenValidUntil)) {
		return domain.CIJob{}, domain.ErrNotFound
	}
	return j, nil
}

// ListReadyJobs returns the jobs waiting for a runner, oldest first.
func (c *CI) ListReadyJobs(ctx context.Context, limit int) ([]domain.CIJob, error) {
	snap := c.db.Snapshot(ctx)
	names := newScopeNames(snap)
	var out []domain.CIJob
	for key := range snap.Prefix(ctx, []byte(readyPrefix)) {
		ref := string(key)[len(readyPrefix)+len(fmt.Sprintf(idFormat, 0))+1:]
		j, err := c.jobByRef(snap, ctx, names, ref)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, j)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListActiveJobs returns the jobs given to a runner and not over.
func (c *CI) ListActiveJobs(ctx context.Context) ([]domain.CIJob, error) {
	snap := c.db.Snapshot(ctx)
	names := newScopeNames(snap)
	var out []domain.CIJob
	for key := range snap.Prefix(ctx, []byte(activePrefix)) {
		j, err := c.jobByRef(snap, ctx, names, strings.TrimPrefix(string(key), activePrefix))
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, nil
}

// ListChecks returns the checks of a commit of the repository of ID id ordered
// by creation time then name.
func (c *CI) ListChecks(ctx context.Context, id domain.RepoID, sha string, limit int) ([]domain.CICheck, bool, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, err := liveScopeOf(ctx, snap, id)
	if err != nil {
		return nil, false, err
	}
	var out []domain.CICheck
	for key, item := range snap.Prefix(ctx, []byte(checksPrefix(sc, sha))) {
		ck, err := decodeCheck(item, repo)
		if err != nil {
			return nil, false, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, ck)
	}
	slices.SortStableFunc(out, func(a, b domain.CICheck) int {
		if d := a.CreatedAt.Compare(b.CreatedAt); d != 0 {
			return d
		}
		return strings.Compare(a.Name, b.Name)
	})
	more := limit > 0 && len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}

// --- retention and deletion ---

// jobCtxKeys lists the contexts keys of every attempt of a run.
func jobCtxKeys(ctx context.Context, snap *kv.Snapshot, runID int64) [][]byte {
	var keys [][]byte
	for key := range snap.Prefix(ctx, []byte(jobCtxPrefix+fmt.Sprintf(idFormat, runID)+"/")) {
		keys = append(keys, slices.Clone(key))
	}
	return keys
}

// runKeys lists every key of a run, its record last: a key is always listed
// after the keys found only through it (a job after its ready, active and
// token indexes; the run after its source, jobs, tokens and annotations), so a
// delete in chunks stopped anywhere leaves a key that lists the rest again.
func (c *CI) runKeys(ctx context.Context, snap *kv.Snapshot, sc repoScope, runID int64) [][]byte {
	return append(runDependentKeys(ctx, snap, runID), runKey(sc, runID))
}

// runDependentKeys is runKeys without the run record.
func runDependentKeys(ctx context.Context, snap *kv.Snapshot, runID int64) [][]byte {
	var keys [][]byte
	keys = append(keys, repoTokenKeys(ctx, snap, runID)...)
	keys = append(keys, annotationKeys(ctx, snap, runID)...)
	keys = append(keys, jobCtxKeys(ctx, snap, runID)...)
	for key, item := range snap.Prefix(ctx, []byte(jobsPrefix(runID))) {
		if j, _, err := decodeJobRecord(item); err == nil {
			ref := jobRef(j.RunID, j.RunAttempt, j.ID)
			keys = append(keys, readyKey(j.ReadyAt, ref), activeKey(ref))
			if j.HasToken() {
				keys = append(keys, jobTokenKey(j.TokenHash))
			}
		}
		keys = append(keys, slices.Clone(key))
	}
	return append(keys, runSrcKey(runID), openKey(runID))
}

// runGlobals are the prefixes of the keys of a run named by its run or job
// ID, which runDependents lists.
var runGlobals = []string{
	runSrcPrefix, openPrefix, jobPrefix, jobCtxPrefix, readyPrefix, activePrefix, jobTokPrefix, annotPrefix,
	repoTokenJobPrefix, resolutionPrefix, repoTokenPrefix, repoTokenHashPrefix,
}

// runDependents lists the keys of a run record other than the record itself,
// for Delete (repoDataFamilies).
func runDependents(ctx context.Context, snap *kv.Snapshot, _ []byte, item kv.Item) [][]byte {
	r, err := decodeRun(item, domain.RepoName{})
	if err != nil {
		return nil
	}
	return runDependentKeys(ctx, snap, r.ID) // the family lists the record after them
}

const sweepChunk = 500

// sweepKeys lists the runs completed before the time and their keys, in the
// order Sweep deletes them. A run's checks are found through its record, so
// they come before runKeys, whose last key is that record: a sweep stopped
// between two chunks keeps the record that finds the rest again. The checks
// and the record are under the scope of the run's key: no repository name is
// needed, so the runs of a repository whose record is gone are swept too.
func (c *CI) sweepKeys(ctx context.Context, snap *kv.Snapshot, before time.Time) ([]int64, [][]byte, error) {
	var ids []int64
	var keys [][]byte
	for key, item := range snap.Prefix(ctx, []byte(runPrefix)) {
		sc, _, ok := cutScope(key, runPrefix)
		if !ok {
			return nil, nil, fmt.Errorf("run key %q", key)
		}
		r, err := decodeRun(item, domain.RepoName{})
		if err != nil {
			return nil, nil, err
		}
		if r.Status != domain.CICompleted || r.CompletedAt.IsZero() || !r.CompletedAt.Before(before) {
			continue
		}
		ids = append(ids, r.ID)
		for ck, it := range snap.Prefix(ctx, []byte(checksPrefix(sc, r.CheckSha()))) {
			// A check belongs to the run only while it is the latest one
			// for its job: leave it when another run replaced it.
			if chk, err := decodeCheck(it, domain.RepoName{}); err == nil && chk.RunID == r.ID {
				keys = append(keys, slices.Clone(ck))
			}
		}
		keys = append(keys, c.runKeys(ctx, snap, sc, r.ID)...)
	}
	return ids, keys, nil
}

// Sweep removes the runs completed before the time.
func (c *CI) Sweep(ctx context.Context, before time.Time) ([]int64, error) {
	snap := c.db.Snapshot(ctx)
	ids, keys, err := c.sweepKeys(ctx, snap, before)
	if err != nil {
		return nil, err
	}
	for len(keys) > 0 {
		n := min(sweepChunk, len(keys))
		var b kv.Batch
		for _, k := range keys[:n] {
			b.Delete(k)
		}
		if _, err := c.db.Apply(ctx, &b); err != nil {
			return nil, fmt.Errorf("sweep CI runs: %w", err)
		}
		keys = keys[n:]
	}
	return ids, nil
}

// --- runners ---

func runnerKey(id string) []byte               { return []byte(runnerPrefix + id) }
func runnerNameKey(n string) []byte            { return []byte(runnerName + strings.ToLower(n)) }
func runnerTokenKey(h domain.TokenHash) []byte { return []byte(runnerTokPref + h.String()) }

// CreateRunner stores the runner, its name index and its token index. A
// replaced runner's priority is kept on the new record, in the same batch.
func (c *CI) CreateRunner(ctx context.Context, r domain.CIRunner, replace bool) ([]domain.CIRunner, error) {
	if err := domain.CheckRunnerPriority(r.Priority); err != nil {
		return nil, err
	}
	priority := r.Priority
	for range createRunTries {
		var b kv.Batch
		var removed []domain.CIRunner
		r.Priority = priority
		if idx, ok := c.db.Get(ctx, runnerNameKey(r.Name)); ok {
			if !replace {
				return nil, domain.ErrAlreadyExists
			}
			old, err := c.GetRunner(ctx, string(idx.Value))
			if err != nil && !errors.Is(err, domain.ErrNotFound) {
				return nil, err
			}
			b.RequireVersion(runnerNameKey(r.Name), idx.Version)
			if err == nil {
				removed = append(removed, old)
				r.Priority = old.Priority
				b.Delete(runnerKey(old.ID))
				b.Delete(runnerTokenKey(old.TokenHash))
			}
		} else {
			b.RequireAbsent(runnerNameKey(r.Name))
		}
		b.RequireAbsent(runnerKey(r.ID))
		b.RequireAbsent(runnerTokenKey(r.TokenHash))
		b.Put(runnerKey(r.ID), encodeRunner(r))
		b.Put(runnerNameKey(r.Name), []byte(r.ID))
		b.Put(runnerTokenKey(r.TokenHash), []byte(r.ID))
		_, err := c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			if !replace {
				if _, ok := c.db.Get(ctx, runnerNameKey(r.Name)); ok {
					return nil, domain.ErrAlreadyExists
				}
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("create runner %q: %w", r.Name, err)
		}
		return removed, nil
	}
	return nil, fmt.Errorf("create runner %q: %w", r.Name, domain.ErrConflict)
}

// GetRunner reads runner/<id>.
func (c *CI) GetRunner(ctx context.Context, id string) (domain.CIRunner, error) {
	item, ok := c.db.Get(ctx, runnerKey(id))
	if !ok || id == "" || strings.Contains(id, "/") {
		return domain.CIRunner{}, domain.ErrNotFound
	}
	return decodeRunner(item.Value)
}

// FindRunnerByToken resolves the token index, then reads the runner.
func (c *CI) FindRunnerByToken(ctx context.Context, hash domain.TokenHash) (domain.CIRunner, error) {
	snap := c.db.Snapshot(ctx)
	idx, ok := snap.Get(ctx, runnerTokenKey(hash))
	if !ok {
		return domain.CIRunner{}, domain.ErrNotFound
	}
	item, ok := snap.Get(ctx, runnerKey(string(idx.Value)))
	if !ok {
		return domain.CIRunner{}, domain.ErrNotFound
	}
	r, err := decodeRunner(item.Value)
	if err != nil {
		return domain.CIRunner{}, err
	}
	if r.TokenHash != hash {
		return domain.CIRunner{}, fmt.Errorf("runner %q: token index does not match the stored hash", r.ID)
	}
	return r, nil
}

// ListRunners returns every runner ordered by name.
func (c *CI) ListRunners(ctx context.Context) ([]domain.CIRunner, error) {
	var out []domain.CIRunner
	for key, item := range c.db.Snapshot(ctx).Prefix(ctx, []byte(runnerPrefix)) {
		r, err := decodeRunner(item.Value)
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b domain.CIRunner) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return out, nil
}

// SetRunnerVersion records the version a runner runs now; an unchanged version
// is not written.
func (c *CI) SetRunnerVersion(ctx context.Context, id, version string) error {
	for range createRunTries {
		item, ok := c.db.Get(ctx, runnerKey(id))
		if !ok || id == "" || strings.Contains(id, "/") {
			return domain.ErrNotFound
		}
		r, err := decodeRunner(item.Value)
		if err != nil {
			return err
		}
		if r.Version == version {
			return nil
		}
		r.Version = version
		var b kv.Batch
		b.RequireVersion(runnerKey(id), item.Version)
		b.Put(runnerKey(id), encodeRunner(r))
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("set runner %q version: %w", id, err)
		}
		return nil
	}
	return fmt.Errorf("set runner %q version: %w", id, domain.ErrConflict)
}

// SetRunnerKinds records capabilities only when changed.
func (c *CI) SetRunnerKinds(ctx context.Context, id string, kinds []string) error {
	for range createRunTries {
		item, ok := c.db.Get(ctx, runnerKey(id))
		if !ok || id == "" || strings.Contains(id, "/") {
			return domain.ErrNotFound
		}
		r, err := decodeRunner(item.Value)
		if err != nil {
			return err
		}
		if slices.Equal(r.Kinds, kinds) {
			return nil
		}
		r.Kinds = slices.Clone(kinds)
		var b kv.Batch
		b.RequireVersion(runnerKey(id), item.Version)
		b.Put(runnerKey(id), encodeRunner(r))
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("set runner %q kinds: %w", id, err)
		}
		return nil
	}
	return fmt.Errorf("set runner %q kinds: %w", id, domain.ErrConflict)
}

// SetRunnerPriority changes the scheduling preference only when changed and
// returns the runner as stored.
func (c *CI) SetRunnerPriority(ctx context.Context, id string, priority int) (domain.CIRunner, error) {
	if err := domain.CheckRunnerPriority(priority); err != nil {
		return domain.CIRunner{}, err
	}
	for range createRunTries {
		item, ok := c.db.Get(ctx, runnerKey(id))
		if !ok || id == "" || strings.Contains(id, "/") {
			return domain.CIRunner{}, domain.ErrNotFound
		}
		r, err := decodeRunner(item.Value)
		if err != nil {
			return domain.CIRunner{}, err
		}
		if r.Priority == priority {
			return r, nil
		}
		r.Priority = priority
		var b kv.Batch
		b.RequireVersion(runnerKey(id), item.Version)
		b.Put(runnerKey(id), encodeRunner(r))
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.CIRunner{}, fmt.Errorf("set runner %q priority: %w", id, err)
		}
		return r, nil
	}
	return domain.CIRunner{}, fmt.Errorf("set runner %q priority: %w", id, domain.ErrConflict)
}

// RemoveRunner removes the runner, its name and its token.
func (c *CI) RemoveRunner(ctx context.Context, id string) (domain.CIRunner, error) {
	for range createRunTries {
		item, ok := c.db.Get(ctx, runnerKey(id))
		if !ok || id == "" || strings.Contains(id, "/") {
			return domain.CIRunner{}, domain.ErrNotFound
		}
		r, err := decodeRunner(item.Value)
		if err != nil {
			return domain.CIRunner{}, err
		}
		var b kv.Batch
		b.RequireVersion(runnerKey(id), item.Version)
		b.Delete(runnerKey(id))
		b.Delete(runnerNameKey(r.Name))
		b.Delete(runnerTokenKey(r.TokenHash))
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.CIRunner{}, fmt.Errorf("remove runner %q: %w", id, err)
		}
		return r, nil
	}
	return domain.CIRunner{}, fmt.Errorf("remove runner %q: %w", id, domain.ErrConflict)
}

func encodeDepsJob(d *domain.CIDepsJob) *storagepb.CIDepsJob {
	if d == nil {
		return nil
	}
	pb := &storagepb.CIDepsJob{GoVersion: d.GoVersion, NodeVersion: d.NodeVersion, Requires: d.Requires}
	if g := d.Generate; g != nil {
		pb.Generate = &storagepb.DependencyGenerate{Command: g.Command, Paths: g.Paths}
	}
	for _, u := range d.Details {
		pb.Details = append(pb.Details, &storagepb.CIDepsUpdate{Ref: encodeDepRef(u.Ref), NewName: u.NewName, Range: u.Range, Manager: u.Manager, ManagerVersion: u.ManagerVersion, Root: u.Root})
	}
	return pb
}

func decodeDepsJob(pb *storagepb.CIDepsJob) *domain.CIDepsJob {
	if pb == nil {
		return nil
	}
	d := &domain.CIDepsJob{GoVersion: pb.GetGoVersion(), NodeVersion: pb.GetNodeVersion(), Requires: pb.GetRequires()}
	if g := pb.GetGenerate(); g != nil {
		d.Generate = &domain.DependencyGenerate{Command: g.GetCommand(), Paths: g.GetPaths()}
	}
	for _, u := range pb.GetDetails() {
		d.Details = append(d.Details, domain.CIDepsUpdate{Ref: decodeDepRef(u.GetRef()), NewName: u.GetNewName(), Range: u.GetRange(), Manager: u.GetManager(), ManagerVersion: u.GetManagerVersion(), Root: u.GetRoot()})
	}
	if len(d.Details) == 0 {
		for _, r := range pb.GetUpdates() { //nolint:staticcheck // jobs queued before schema 12 carry only the deprecated field
			d.Details = append(d.Details, domain.CIDepsUpdate{Ref: decodeDepRef(r)})
		}
	}
	return d
}

func encodeCall(c *domain.CICall) *storagepb.CICall {
	if c == nil {
		return nil
	}
	return &storagepb.CICall{
		Uses: c.Uses, Path: c.Path, Repository: c.Repository, Ref: c.Ref, Sha: c.Sha, Yaml: c.YAML, InputsJson: c.InputsJSON,
		Secrets: c.Secrets, Inherit: c.Inherit, Depth: int32(c.Depth), Expanded: c.Expanded, Concurrency: encodeConcurrency(c.Concurrency), Admitted: c.Admitted, SecretCtx: c.SecretCtx, //nolint:gosec // at most 4
	}
}

func decodeCall(pb *storagepb.CICall) *domain.CICall {
	if pb == nil {
		return nil
	}
	return &domain.CICall{
		Uses: pb.GetUses(), Path: pb.GetPath(), Repository: pb.GetRepository(), Ref: pb.GetRef(), Sha: pb.GetSha(), YAML: pb.GetYaml(),
		InputsJSON: pb.GetInputsJson(), Secrets: pb.GetSecrets(), Inherit: pb.GetInherit(), Depth: int(pb.GetDepth()), Expanded: pb.GetExpanded(), Concurrency: decodeConcurrency(pb.GetConcurrency()),
		Admitted: pb.GetAdmitted(), SecretCtx: pb.GetSecretCtx(),
	}
}
