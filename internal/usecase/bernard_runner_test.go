// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/deps"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

const (
	textOld = "v0.20.0"
	textNew = "v0.21.0"
)

func goModText(goLine, extra, textVersion string) string {
	return "module example.com/m\n\n" + goLine + "\n" + extra + "\nrequire (\n\tgolang.org/x/text " + textVersion + "\n\tgolang.org/x/net v0.30.0\n)\n"
}

func sumLine(mod, version string) string {
	return mod + " " + version + " h1:" + base64.StdEncoding.EncodeToString(make([]byte, 32)) + "\n"
}

// runnerRig is Open and the report of a Go job, over the real Go ecosystem and
// a mocked actions ecosystem applied in the server.
type runnerRig struct {
	*openRig
	files   map[string]string // the files at the tip
	started ports.DepsRunParams
	starts  int

	// A small forge: branches, commits and merge requests.
	branches map[string]domain.ObjectID
	trees    []map[domain.TreePath][]byte // the changes of each written tree
	commits  []string                     // the commit objects, in order
	mrs      map[int64]domain.MergeRequest
	nextMR   int64
	readied  []int64
	edits    []ports.EditMergeRequestParams
	onPush   func(domain.RefUpdate) // called as CI hears of each Bernard push
	moveErr  error                  // the error of the next UpdateBranch, once
	movedErr error                  // the error of the next UpdateBranch, once, after it moved the branch
	sameTree bool                   // CommitTree answers the tree WriteTree wrote: an unchanged tree
}

// commitIDs are the ids WriteCommit hands out, in order.
var commitIDs = []string{"d", "e", "f", "1", "2", "3"}

// fakeForge backs git and the merge requests of rr with a stateful fake.
func (rr *runnerRig) fakeForge() {
	t := rr.t
	rr.branches, rr.mrs, rr.nextMR = map[string]domain.ObjectID{}, map[int64]domain.MergeRequest{}, 7
	rr.git.EXPECT().BranchHead(mock.Anything, testRepoID(rr.repo.String()), mock.MatchedBy(func(b string) bool { return b != "main" })).RunAndReturn(
		func(_ context.Context, _ domain.RepoID, b string) (domain.ObjectID, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			rr.step("BranchHead " + b)
			if h, ok := rr.branches[b]; ok {
				return h, nil
			}
			return domain.ObjectID{}, domain.ErrNotFound
		}).Maybe()
	rr.git.EXPECT().WriteTree(mock.Anything, testRepoID(rr.repo.String()), oid("a"), mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoID, _ domain.ObjectID, ch map[domain.TreePath][]byte) (domain.ObjectID, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			rr.step("WriteTree")
			rr.trees = append(rr.trees, ch)
			return oid("b"), nil
		}).Maybe()
	rr.signer.EXPECT().Sign(mock.Anything).Return("-----BEGIN SSH SIGNATURE-----\nAAAA\n-----END SSH SIGNATURE-----\n", nil).Maybe()
	rr.git.EXPECT().WriteCommit(mock.Anything, testRepoID(rr.repo.String()), mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoID, obj []byte) (domain.ObjectID, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		rr.commits = append(rr.commits, string(obj))
		return oid(commitIDs[len(rr.commits)-1]), nil
	}).Maybe()
	rr.tips.EXPECT().WriteRefTips(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	rr.git.EXPECT().CommitTree(mock.Anything, testRepoID(rr.repo.String()), mock.Anything).RunAndReturn(func(context.Context, domain.RepoID, domain.ObjectID) (domain.ObjectID, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		rr.step("CommitTree")
		if rr.sameTree {
			return oid("b"), nil
		}
		return oid("9"), nil
	}).Maybe()
	rr.git.EXPECT().UpdateBranch(mock.Anything, testRepoID(rr.repo.String()), mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoID, b string, old, next domain.ObjectID) error {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			if err := rr.moveErr; err != nil {
				rr.moveErr = nil
				return err
			}
			if rr.branches[b] != old {
				return domain.ErrConflict
			}
			rr.branches[b] = next
			rr.step("UpdateBranch")
			if err := rr.movedErr; err != nil {
				rr.movedErr = nil
				return err
			}
			return nil
		}).Maybe()
	rr.ci.EXPECT().OnPush(mock.Anything, rr.repo, mock.Anything, mock.Anything, mock.Anything).Run(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, ups []domain.RefUpdate, _ domain.Principal) {
		rr.mu.Lock()
		rr.step("OnPush")
		rr.mu.Unlock()
		if rr.onPush != nil {
			for _, u := range ups {
				rr.onPush(u)
			}
		}
	}).Maybe()
	rr.mrst.EXPECT().OpenBySource(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, id domain.RepoID, _ []string, _ int) ([]int64, bool, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		if id != rr.rec.RepoID { // the store reads the scope of id
			return nil, false, domain.ErrNotFound
		}
		rr.step("OpenBySource")
		return nil, false, nil
	}).Maybe()
	rr.mrst.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, id domain.RepoID, n int64) (domain.MergeRequest, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		if id != rr.rec.RepoID { // the store reads the scope of id
			return domain.MergeRequest{}, domain.ErrNotFound
		}
		rr.step("MRGet")
		mr, ok := rr.mrs[n]
		if !ok {
			return domain.MergeRequest{}, domain.ErrNotFound
		}
		return mr, nil
	}).Maybe()
	rr.openRig.mrs.EXPECT().Create(mock.Anything, mock.Anything, rr.repo, mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, _ domain.RepoName, params ports.CreateMergeRequestParams) (domain.MergeRequest, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			rr.creator, rr.created = p, params
			title, err := domain.ParseMRTitle(params.Title)
			require.NoError(t, err)
			desc, err := domain.ParsePlainText(params.Description)
			require.NoError(t, err)
			mr := domain.MergeRequest{Repo: rr.repo, Number: rr.nextMR, State: domain.MRStateOpen, Title: title, Description: desc, Source: params.Source, Target: params.Target}
			rr.mrs[mr.Number] = mr
			rr.nextMR++
			return mr, nil
		}).Maybe()
	rr.openRig.mrs.EXPECT().Edit(mock.Anything, mock.Anything, rr.repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.Principal, _ domain.RepoName, n int64, params ports.EditMergeRequestParams) (domain.MergeRequest, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			mr := rr.mrs[n]
			if params.Title != nil {
				mr.Title, _ = domain.ParseMRTitle(*params.Title)
			}
			if params.Description != nil {
				mr.Description, _ = domain.ParsePlainText(*params.Description)
			}
			rr.mrs[n], rr.edits = mr, append(rr.edits, params)
			return mr, nil
		}).Maybe()
	rr.openRig.mrs.EXPECT().MarkReady(mock.Anything, mock.Anything, rr.repo, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.Principal, _ domain.RepoName, n int64) (domain.MergeRequest, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			mr := rr.mrs[n]
			title, ok := domain.ReadyTitle(mr.Title)
			if !ok {
				return domain.MergeRequest{}, domain.ErrPreconditionFailed
			}
			mr.Title = title
			rr.mrs[n], rr.readied = mr, append(rr.readied, n)
			return mr, nil
		}).Maybe()
}

// mr returns the merge request number n of the fake forge.
func (rr *runnerRig) mr(n int64) domain.MergeRequest {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	return rr.mrs[n]
}

const runnerRunID = 77

func newRunnerRig(t *testing.T, goMod string) *runnerRig {
	t.Helper()
	rr := &runnerRig{files: map[string]string{
		"go.mod":    goMod,
		"go.sum":    sumLine("golang.org/x/text", "v0.20.0"),
		botWorkflow: "old",
	}}
	rr.openRig = newOpenRigWith(t, func(r *openRig) []ports.DepsEcosystem {
		r.eco.EXPECT().Name().Return(domain.EcosystemActions).Maybe()
		r.eco.EXPECT().ApplyInServer().Return(true).Maybe()
		wf, err := domain.ParseTreePath(botWorkflow)
		require.NoError(t, err)
		r.eco.EXPECT().Apply(mock.Anything, mock.Anything).Return(map[domain.TreePath][]byte{wf: []byte("new")}, nil).Maybe()
		r.eco.EXPECT().Validate(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil).Maybe()
		return []ports.DepsEcosystem{deps.GoMod{}, r.eco}
	})
	rr.fakeForge()
	rr.treeReads(testRepoID(rr.repo.String()))
	rr.runs.EXPECT().StartDepsRun(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, p ports.DepsRunParams) (domain.CIRun, error) {
			rr.mu.Lock()
			defer rr.mu.Unlock()
			rr.step("StartDepsRun")
			rr.started, rr.starts = p, rr.starts+1
			return domain.CIRun{Repo: p.Repo, ID: runnerRunID, Sha: p.Sha, Ref: p.Ref, Event: domain.CIEventDependencies}, nil
		}).Maybe()
	rr.meta.EXPECT().Get(mock.Anything, rr.repo).Return(domain.Repo{Name: rr.repo, ID: rr.rec.RepoID}, nil).Maybe()
	rr.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(rr.repo.String())).Return("main", true, nil).Maybe()
	rr.git.EXPECT().BranchHead(mock.Anything, testRepoID(rr.repo.String()), "main").Return(oid("a"), nil).Maybe()
	return rr
}

// treeReads serves the files of the rig from the tree of the repository with
// ID id.
func (rr *runnerRig) treeReads(id domain.RepoID) {
	rr.reader.EXPECT().ListPaths(mock.Anything, id, mock.Anything, domain.MaxPathEntries, domain.MaxPathBytes).RunAndReturn(func(context.Context, domain.RepoID, domain.Revision, int, int) (domain.PathList, error) {
		var paths []string
		for p := range rr.files {
			paths = append(paths, p)
		}
		return domain.PathList{Paths: paths}, nil
	}).Maybe()
	rr.reader.EXPECT().OpenBlob(mock.Anything, id, domain.RevisionOf(oid("a")), mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoID, _ domain.Revision, p domain.TreePath) (domain.BlobInfo, io.ReadCloser, error) {
			c, ok := rr.files[p.String()]
			if !ok {
				return domain.BlobInfo{}, nil, domain.ErrNotFound
			}
			return domain.BlobInfo{Size: int64(len(c))}, io.NopCloser(strings.NewReader(c)), nil
		}).Maybe()
}

func goUpdate() domain.DepUpdate {
	return domain.DepUpdate{
		DepRef:  domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "golang.org/x/text", Version: "v0.21.0"},
		Current: "v0.20.0", Kind: domain.DepMinor,
	}
}

func (rr *runnerRig) open(ups ...domain.DepUpdate) domain.RepoDeps {
	rr.t.Helper()
	rr.rec.Base().Updates = ups
	refs := make([]domain.DepRef, len(ups))
	for i, u := range ups {
		refs[i] = u.DepRef
	}
	got, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, domain.DepBatchKey(""), refs)
	require.NoError(rr.t, err)
	return got
}

// end tells Bernard the job of the run Open started ended with the report and
// the conclusion, as CI does.
func (rr *runnerRig) end(report *ports.DepsReport, conclusion domain.CIConclusion) {
	rr.t.Helper()
	require.Equal(rr.t, 1, rr.starts, "Open started a run")
	run, job := rr.endedRun(conclusion)
	rr.b.DepsJobEnded(context.Background(), run, job, report)
}

func (rr *runnerRig) endedRun(conclusion domain.CIConclusion) (domain.CIRun, domain.CIJob) {
	job := rr.started.Job
	run := domain.CIRun{
		Repo: rr.repo, ID: runnerRunID, Sha: rr.started.Sha, Ref: rr.started.Ref, Event: domain.CIEventDependencies,
		Status: domain.CICompleted, Conclusion: conclusion,
	}
	return run, domain.CIJob{
		ID: domain.NewJobID(runnerRunID, 0, 0), RunID: runnerRunID, Repo: rr.repo, RepoID: rr.started.RepoID, Deps: &job,
		Phase: domain.CIPhaseEnded, Conclusion: conclusion,
	}
}

func goReport(goMod, goSum string) *ports.DepsReport {
	return &ports.DepsReport{Files: []ports.DepsFile{
		{Path: "go.mod", Content: []byte(goMod)}, {Path: "go.sum", Content: []byte(goSum)},
	}}
}

func TestBernardOpenGoStartsARunAtTheTip(t *testing.T) {
	for _, c := range []struct{ name, goMod, want string }{
		{"go only", goModText("go 1.24", "", textOld), "1.24"},
		{"toolchain higher", goModText("go 1.24", "toolchain go1.25.1\n", textOld), "1.25.1"},
		{"go higher", goModText("go 1.26.0", "toolchain go1.24.3\n", textOld), "1.26.0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, c.goMod)
			got := rr.open(goUpdate(), actionUpdate())
			assert.Equal(t, domain.DepsApplying, got.Base().State)
			assert.EqualValues(t, runnerRunID, got.Base().RunID)
			assert.Equal(t, []domain.DepUpdate{goUpdate(), actionUpdate()}, got.Base().RunUpdates, "every pending update is kept for the commit")

			assert.Equal(t, ports.DepsRunParams{
				Repo: rr.repo, RepoID: testRepoID(rr.repo.String()), Ref: "refs/heads/main", Sha: oid("a").String(), Title: "build(deps): update 2 dependencies",
				Job:   domain.CIDepsJob{GoVersion: c.want, Details: []domain.CIDepsUpdate{{Ref: goUpdate().DepRef}}, Requires: []string{"deps"}}, // only the runner-side updates
				Label: "ubuntu-latest", Timeout: 10 * time.Minute,
			}, rr.started)
		})
	}
}

func TestBernardOpenWhileApplyingStartsNoSecondRun(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, domain.DepBatchKey(""), []domain.DepRef{goUpdate().DepRef})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	assert.Equal(t, 1, rr.starts)
	assert.Equal(t, domain.DepsApplying, rr.snapshot().Batches[0].State, "the first run is still the record's")
	assert.EqualValues(t, runnerRunID, rr.snapshot().Batches[0].RunID)
}

func TestBernardOpenStartFailureFailsTheRecord(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.runs.ExpectedCalls = nil
	rr.runs.EXPECT().StartDepsRun(mock.Anything, mock.Anything).Return(domain.CIRun{}, errors.New("store down\nsecond line"))
	rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
	_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, domain.DepBatchKey(""), []domain.DepRef{goUpdate().DepRef})
	require.Error(t, err)
	got := rr.snapshot()
	assert.Equal(t, domain.DepsFailed, got.Base().State)
	assert.Equal(t, "start the dependency run: store down\nsecond line", got.Base().Error)
	assert.Zero(t, got.Base().RunID)
}

// A record that moved while the run was being created does not keep it: the
// run is cancelled and the record stays as the other transition left it.
func TestBernardOpenCancelsTheRunWhenTheRecordMoved(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.runs.ExpectedCalls = nil
	rr.runs.EXPECT().StartDepsRun(mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, ports.DepsRunParams) (domain.CIRun, error) {
			rr.mu.Lock()
			rr.rec.Base().Updates = nil // the daily check ran meanwhile
			rr.mu.Unlock()
			return domain.CIRun{Repo: rr.repo, ID: 5}, nil
		})
	rr.runs.EXPECT().CancelDepsRun(mock.Anything, rr.rec.RepoID, int64(5)).Return(nil).Once()
	rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
	_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, domain.DepBatchKey(""), []domain.DepRef{goUpdate().DepRef})
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	got := rr.snapshot()
	assert.Equal(t, domain.DepsDrafted, got.Base().State, "the draft is open, waiting for a run")
	assert.Zero(t, got.Base().RunID)
}

func TestBernardOpenGoRefusesABadGoVersion(t *testing.T) {
	for _, line := range []string{"go 1.25rc1", "go 2.0"} {
		rr := newRunnerRig(t, goModText(line, "", textOld))
		rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
		_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, domain.DepBatchKey(""), []domain.DepRef{goUpdate().DepRef})
		require.Error(t, err, line)
		assert.Equal(t, domain.DepsFailed, rr.rec.Base().State)
		assert.Contains(t, rr.rec.Base().Error, "Go version")
		assert.Zero(t, rr.starts, "no run was started")
	}
}

func TestBernardRunnerReportIsRejected(t *testing.T) {
	good := goModText("go 1.24", "", textNew)
	goodSum := sumLine("golang.org/x/text", "v0.21.0")
	mk := func(files ...ports.DepsFile) *ports.DepsReport { return &ports.DepsReport{Files: files} }
	file := func(p, c string) ports.DepsFile { return ports.DepsFile{Path: p, Content: []byte(c)} }
	many := make([]ports.DepsFile, 65)
	for i := range many {
		many[i] = file("go.sum", goodSum)
	}
	for _, c := range []struct {
		name   string
		report *ports.DepsReport
		want   string
	}{
		{"extra path", mk(file("go.mod", good), file("evil.sh", "x")), "unexpected report path"},
		{"other directory", mk(file("sub/go.mod", good)), "unexpected report path"},
		{"duplicate path", mk(file("go.mod", good), file("go.mod", good)), "duplicate report path"},
		{"too many files", &ports.DepsReport{Files: many}, "at most 64"},
		{"oversize file", mk(file("go.sum", strings.Repeat("a", 2<<20+1))), "larger than"},
		{"total size", mk(ports.DepsFile{Path: "go.mod", Content: make([]byte, 2<<20)}, ports.DepsFile{Path: "go.sum", Content: make([]byte, 2<<20)}), "malformed"},
		{"new replace", mk(file("go.mod", goModText("go 1.24", "replace golang.org/x/net => ../net\n", textNew)), file("go.sum", goodSum)), "module directives changed"},
		{"changed go directive", mk(file("go.mod", goModText("go 1.25", "", textNew))), "module directives changed"},
		{"go 1.24 to 1.24.1 refused", mk(file("go.mod", goModText("go 1.24.1", "", textNew))), "module directives changed"},
		{"go 1.24 to 1.25.0 refused", mk(file("go.mod", goModText("go 1.25.0", "", textNew))), "module directives changed"},
		{"unrequested direct downgrade", mk(file("go.mod", strings.Replace(good, "x/net v0.30.0", "x/net v0.29.0", 1))), "unrequested direct requirement"},
		{"requested version missing", mk(file("go.mod", goModText("go 1.24", "", "v0.20.1"))), "requested version missing"},
		{"malformed go.sum", mk(file("go.mod", good), file("go.sum", "nonsense\n")), "malformed go.sum"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.open(goUpdate())
			rr.end(c.report, domain.CISuccess)
			assert.Equal(t, domain.DepsFailed, rr.rec.Base().State)
			assert.Contains(t, rr.rec.Base().Error, c.want)
			assert.NotContains(t, rr.rec.Base().Error, "\n", "one line")
			assert.EqualValues(t, runnerRunID, rr.rec.Base().RunID, "the record keeps the link to the run")
			assert.EqualValues(t, 7, rr.rec.Base().MR, "the draft stays")
			assert.True(t, rr.mr(7).IsDraft())
		})
	}
}

func TestBernardRunnerReportOversizeTotal(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	// Four 2 MiB files cannot all be allowed paths: use the limit through two
	// directories' worth of files.
	rr.end(&ports.DepsReport{Files: []ports.DepsFile{
		{Path: "go.mod", Content: make([]byte, 2<<20)}, {Path: "go.sum", Content: make([]byte, 2<<20)},
	}}, domain.CISuccess)
	assert.Equal(t, domain.DepsFailed, rr.rec.Base().State)
}

func TestBernardRunnerReportSuccessPublishesFromTheJobCommit(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	wf := mustPath(t, botWorkflow)
	mod, sum := mustPath(t, "go.mod"), mustPath(t, "go.sum")

	got := rr.open(goUpdate(), actionUpdate())
	require.Equal(t, domain.DepsApplying, got.Base().State)
	rr.end(goReport(goMod, goSum), domain.CISuccess)

	assert.Equal(t, domain.DepsIdle, rr.rec.Base().State)
	assert.Empty(t, rr.rec.Base().Error)
	assert.EqualValues(t, runnerRunID, rr.rec.Base().RunID, "the record keeps the link to the last run")
	assert.Empty(t, rr.rec.Base().RunUpdates)
	assert.EqualValues(t, 7, rr.rec.Base().MR)
	assert.ElementsMatch(t, []domain.DepRef{goUpdate().DepRef, actionUpdate().DepRef}, rr.rec.Base().MRVersions)
	require.Len(t, rr.trees, 2)
	assert.Equal(t, map[domain.TreePath][]byte{mod: []byte(goMod), sum: []byte(goSum), wf: []byte("new")}, rr.trees[1], "the final tree is the run's commit with the report and the server changes")
	assert.Equal(t, oid("e"), rr.branches["bernard/deps"])
	assert.Equal(t, oid("e"), rr.rec.Base().Head)
	assert.Contains(t, rr.commits[1], "\nparent "+oid("d").String()+"\n", "the final commit follows the draft")
	mr := rr.mr(7)
	assert.Equal(t, "build(deps): update 2 dependencies", mr.Title.String())
	assert.Contains(t, mr.Description.String(), "golang.org/x/text v0.20.0 \u2192 v0.21.0")
	assert.Contains(t, mr.Description.String(), "actions/checkout")
}

func TestBernardRunnerReportGoOnlyWithNoActions(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	goMod := goModText("go 1.24", "", textNew)
	mod := mustPath(t, "go.mod")
	rr.open(goUpdate())
	// An unchanged go.sum is not part of the commit.
	rr.end(goReport(goMod, rr.files["go.sum"]), domain.CISuccess)
	assert.Equal(t, domain.DepsIdle, rr.rec.Base().State)
	assert.EqualValues(t, 7, rr.rec.Base().MR)
	assert.Equal(t, map[domain.TreePath][]byte{mod: []byte(goMod)}, rr.trees[1])
}

func TestBernardRunnerFailureKeepsOutput(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.end(&ports.DepsReport{Error: "go get failed\ngo: example.com/x@v9: not found"}, domain.CIFailure)
	got := rr.snapshot()
	assert.Equal(t, domain.DepsFailed, got.Base().State)
	assert.Equal(t, "go get failed\ngo: example.com/x@v9: not found", got.Base().Error)
	assert.EqualValues(t, runnerRunID, got.Base().RunID)
	assert.Empty(t, got.Base().RunUpdates)
}

func TestBernardClosingTheMRCancelsTheRun(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	other := actionUpdate()
	got := rr.open(goUpdate(), other)
	require.Equal(t, domain.DepsApplying, got.Base().State)
	require.EqualValues(t, 7, got.Base().MR, "the draft is open")
	rr.mu.Lock()
	rr.rec.Base().MRVersions = []domain.DepRef{goUpdate().DepRef} // the draft holds only the Go update
	rr.mu.Unlock()
	rr.runs.EXPECT().CancelDepsRun(mock.Anything, rr.rec.RepoID, int64(runnerRunID)).Return(nil).Once()

	rr.startWatch()
	rr.events <- domain.MergeRequestClosed{RepoID: rr.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: rr.repo, Number: 7}}
	require.Eventually(t, func() bool { return rr.snapshot().Batches[0].State == domain.DepsIdle }, 5*time.Second, 5*time.Millisecond)

	snap := rr.snapshot()
	assert.EqualValues(t, runnerRunID, snap.Base().RunID, "the link to the cancelled run stays")
	assert.Empty(t, snap.Base().RunUpdates)
	assert.Equal(t, []domain.DepUpdate{other}, snap.Base().Updates, "the closed versions are gone, the rest remains")
	assert.Zero(t, snap.Base().MR)

	// The cancelled job ends: the record left the run, nothing is published
	// (no git mock is called) and nothing is written.
	rr.end(nil, domain.CICancelled)
	assert.Equal(t, snap, rr.snapshot())
}

func TestBernardClosingTheMRWithoutARunCancelsNothing(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.rec = domain.RepoDeps{Repo: rr.repo, RepoID: testRepoID(rr.repo.String()), Batches: []domain.DepBatch{{MR: 4, RunID: 9, MRVersions: []domain.DepRef{goUpdate().DepRef}, Updates: []domain.DepUpdate{goUpdate()}}}}
		rr.startWatch()
		rr.events <- domain.MergeRequestClosed{RepoID: rr.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: rr.repo, Number: 4}}
		synctest.Wait()
		assert.Zero(t, rr.snapshot().Batches[0].MR)
		assert.EqualValues(t, 9, rr.snapshot().Batches[0].RunID) // CancelDepsRun is not expected: the mock would fail
	})
}

func TestBernardReportDroppedWhenRecordLeftTheRun(t *testing.T) {
	for _, c := range []struct {
		name string
		move func(*domain.RepoDeps)
	}{
		{"idle", func(r *domain.RepoDeps) { r.Base().State = domain.DepsIdle }},
		{"another run", func(r *domain.RepoDeps) { r.Base().RunID = runnerRunID + 1 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.open(goUpdate())
			rr.mu.Lock()
			c.move(&rr.rec)
			moved := rr.rec
			rr.mu.Unlock()
			goMod := goModText("go 1.24", "", textNew)
			rr.end(goReport(goMod, rr.files["go.sum"]), domain.CISuccess)
			assert.Equal(t, moved, rr.snapshot(), "no write, nothing published")
			rr.end(&ports.DepsReport{Error: "late"}, domain.CIFailure)
			assert.Equal(t, moved, rr.snapshot())
		})
	}
}

// The daily check rewrites Updates while the run works; the run still commits
// what it started with.
func TestBernardCommitsTheUpdatesTheRunStartedWith(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.open(goUpdate())
	rr.mu.Lock()
	rr.rec.Base().Updates = []domain.DepUpdate{{DepRef: depRef("other/mod", "v1.0.0"), Current: "v0.9.0", Kind: domain.DepMajor, New: true}}
	rr.mu.Unlock()

	rr.end(goReport(goMod, goSum), domain.CISuccess)
	got := rr.snapshot()
	assert.Equal(t, domain.DepsIdle, got.Base().State)
	assert.Equal(t, []domain.DepRef{goUpdate().DepRef}, got.Base().MRVersions)
	mr := rr.mr(7)
	assert.Contains(t, mr.Description.String(), "golang.org/x/text")
	assert.NotContains(t, mr.Description.String(), "other/mod")
	assert.Equal(t, "build(deps): update 1 dependency", mr.Title.String())
}

func TestBernardGoVersionComesFromTheUpdatedModules(t *testing.T) {
	sub := func(dir string) domain.DepUpdate {
		u := goUpdate()
		u.Directory = dir
		return u
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		ups   []domain.DepUpdate
		want  string
	}{
		{"no root go.mod", map[string]string{"sub/go.mod": goModText("go 1.23", "", textOld)}, []domain.DepUpdate{sub("sub")}, "1.23"},
		{"nested higher than root", map[string]string{
			"go.mod": goModText("go 1.22", "", textOld), "sub/go.mod": goModText("go 1.25", "toolchain go1.25.2\n", textOld),
		}, []domain.DepUpdate{sub("sub")}, "1.25.2"},
		{"highest of the modules", map[string]string{
			"a/go.mod": goModText("go 1.23", "", textOld), "b/go.mod": goModText("go 1.24.1", "", textOld),
		}, []domain.DepUpdate{sub("a"), sub("b")}, "1.24.1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, "")
			rr.files = c.files
			rr.open(c.ups...)
			assert.Equal(t, c.want, rr.started.Job.GoVersion)
		})
	}
}

func TestBernardRunnerReportListsGoSideEffects(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	mod := strings.Replace(goModText("go 1.24", "", textNew), "x/net v0.30.0", "x/net v0.31.0", 1)
	sum := sumLine("golang.org/x/text", textNew)
	rr.open(goUpdate())
	rr.end(goReport(mod, sum), domain.CISuccess)
	assert.Equal(t, domain.DepsIdle, rr.rec.Base().State)
	assert.Contains(t, rr.mr(7).Description.String(), "## Also changed by Go")
	assert.Contains(t, rr.mr(7).Description.String(), "- `golang.org/x/net` v0.30.0 → v0.31.0")
}

func TestBernardCheckDepsReportDoesNotPublishAndDropsSupersededRuns(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	run, job := rr.endedRun(domain.CISuccess)
	report := goReport(goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", textNew))
	require.NoError(t, rr.b.CheckDepsReport(context.Background(), run, job, *report))
	assert.Equal(t, domain.DepsApplying, rr.rec.Base().State)
	assert.True(t, rr.mr(rr.rec.Base().MR).IsDraft(), "the merge request is still the draft")
	assert.Len(t, rr.commits, 1, "nothing published")
	rr.rec.Base().RunID++
	require.NoError(t, rr.b.CheckDepsReport(context.Background(), run, job, ports.DepsReport{Files: []ports.DepsFile{{Path: "evil.sh"}}}))
}

// The check reads the record without the repository lock that publication
// holds during its git writes. A regression deadlocks here, which go test
// -timeout reports.
func TestBernardCheckDepsReportDoesNotWaitForTheRepositoryLock(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	run, job := rr.endedRun(domain.CISuccess)
	report := goReport(goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", textNew))
	rr.b.UnderRepoLock(rr.repo, func() {
		require.NoError(t, rr.b.CheckDepsReport(context.Background(), run, job, *report))
	})
}

func TestBernardCheckDepsReportClassifiesReadFailures(t *testing.T) {
	good := goReport(goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", textNew))
	t.Run("go.mod absent at the commit is a permanent refusal", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.open(goUpdate())
		delete(rr.files, "go.mod")
		run, job := rr.endedRun(domain.CISuccess)
		err := rr.b.CheckDepsReport(context.Background(), run, job, *good)
		require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})
	t.Run("a git failure stays transient", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.open(goUpdate())
		boom := errors.New("git is down")
		rr.reader.ExpectedCalls = nil
		rr.reader.EXPECT().OpenBlob(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.BlobInfo{}, nil, boom)
		run, job := rr.endedRun(domain.CISuccess)
		err := rr.b.CheckDepsReport(context.Background(), run, job, *good)
		require.ErrorIs(t, err, boom)
		assert.NotErrorIs(t, err, domain.ErrInvalid)
		assert.NotErrorIs(t, err, domain.ErrPreconditionFailed)
	})
	t.Run("an oversize go.mod is a permanent refusal", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.open(goUpdate())
		rr.files["go.mod"] = strings.Repeat("x", 3<<20)
		run, job := rr.endedRun(domain.CISuccess)
		err := rr.b.CheckDepsReport(context.Background(), run, job, *good)
		require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})
}

func TestBernardOpenMajorBatchByKey(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	up := goUpdate()
	key := domain.FamilyBatchKey(up, nil)
	base := domain.DepBatch{State: domain.DepsApplying, RunID: 900, MR: 17}
	rr.rec.Batches = []domain.DepBatch{base, {Key: key, Updates: []domain.DepUpdate{up}}}
	rr.b.SetConcurrencyForTest(2) // the base batch holds one slot
	_, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, "missing", []domain.DepRef{up.DepRef})
	require.ErrorIs(t, err, domain.ErrNotFound)
	require.Zero(t, rr.starts)
	_, err = rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, key, nil)
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	got, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, key, []domain.DepRef{up.DepRef})
	require.NoError(t, err)
	require.Equal(t, base, got.Batches[0])
	require.Equal(t, domain.DepsApplying, got.Batches[1].State)
	require.Equal(t, int64(runnerRunID), got.Batches[1].RunID)
	require.Equal(t, []domain.DepUpdate{up}, got.Batches[1].RunUpdates)
	require.Equal(t, domain.BotSubject(got.Batches[1]), rr.started.Title)
}

func TestBernardPathMajorReport(t *testing.T) {
	for _, c := range []struct {
		name, file, content string
		valid               bool
	}{
		{"valid", "main.go", "package main\nimport _ \"example.com/lib/v2/sub\"\nvar X = 1\n", true},
		{"non import", "main.go", "package main\nimport _ \"example.com/lib/v2/sub\"\nvar X = 2\n", false},
		{"disallowed", "README.md", "oops", false},
		{"nested module", "nested/main.go", "package main\nimport _ \"example.com/lib/v2/sub\"\nvar X = 1\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, "module example.com/app\ngo 1.24\nrequire example.com/lib v1.0.0\n")
			rr.files["main.go"] = "package main\nimport _ \"example.com/lib/sub\"\nvar X = 1\n"
			rr.files["nested/go.mod"] = "module example.com/nested\n"
			rr.files["nested/main.go"] = rr.files["main.go"]
			u := domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/lib", Version: "v2.0.0"}, Current: "v1.0.0", NewName: "example.com/lib/v2"}
			rr.open(u)
			run, job := rr.endedRun(domain.CISuccess)
			report := ports.DepsReport{Files: []ports.DepsFile{{Path: "go.mod", Content: []byte("module example.com/app\ngo 1.24\nrequire example.com/lib/v2 v2.0.0\n")}, {Path: c.file, Content: []byte(c.content)}}}
			err := rr.b.CheckDepsReport(context.Background(), run, job, report)
			if c.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, domain.ErrInvalid)
			}
		})
	}
}

func TestBernardOpenRequiresCapableRunner(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kinds, labels []string
		newName, want string
	}{
		{"no runners", nil, nil, "", "deps"},
		{"wrong label", []string{"deps"}, []string{"other"}, "", "deps"},
		{"old runner", []string{"deps"}, []string{"ubuntu-latest"}, "golang.org/x/text/v2", "deps.gomod-path-majors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.runners = nil
			if tc.labels != nil {
				rr.runners = []domain.CIRunner{{Labels: tc.labels, Kinds: tc.kinds}}
			}
			u := goUpdate()
			u.NewName = tc.newName
			rr.rec.Base().Updates = []domain.DepUpdate{u}
			_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, "", []domain.DepRef{u.DepRef})
			require.ErrorContains(t, err, "no runner supports "+tc.want+" updates")
			require.Equal(t, domain.DepsFailed, rr.rec.Base().State)
			require.Contains(t, rr.rec.Base().Error, "no runner supports "+tc.want+" updates")
			require.Zero(t, rr.starts)
		})
	}
}

// The report check reads only the files of the updates: no listing (which may
// be truncated in a large repository) and no go.sum needed at the commit.
func TestBernardCheckDepsReportReadsOnlyTheUpdateInputs(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	delete(rr.files, "go.sum") // a module without dependencies has none
	rr.reader.ExpectedCalls = slices.DeleteFunc(rr.reader.ExpectedCalls, func(c *mock.Call) bool { return c.Method == "ListPaths" })
	run, job := rr.endedRun(domain.CISuccess)
	report := goReport(goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", textNew))
	require.NoError(t, rr.b.CheckDepsReport(context.Background(), run, job, *report))
	rr.reader.AssertNotCalled(t, "ListPaths", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

// With two required kinds, the error names the first one no labelled runner
// advertises, not the last one required.
func TestBernardOpenNamesTheMissingRunnerKind(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kinds []string
		want  string
	}{
		{"first kind missing", []string{"deps.gomod-path-majors"}, "deps"},
		{"second kind missing", []string{"deps"}, "deps.gomod-path-majors"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.runners = []domain.CIRunner{
				{Labels: []string{"ubuntu-latest"}, Kinds: tc.kinds},
				{Labels: []string{"other"}, Kinds: []string{"deps", "deps.gomod-path-majors"}},
			}
			u := goUpdate()
			u.NewName = "golang.org/x/text/v2"
			rr.rec.Base().Updates = []domain.DepUpdate{u}
			_, err := rr.b.OpenNow(context.Background(), domain.Owner(), rr.repo, "", []domain.DepRef{u.DepRef})
			require.EqualError(t, err, "failed precondition: no runner supports "+tc.want+" updates")
		})
	}
}

// A changed Go file larger than the report cap is never compared by its
// header: a runner could otherwise replace it with its first kilobytes.
func TestBernardPathMajorReportRefusesTruncatedLargeGoFile(t *testing.T) {
	rr := newRunnerRig(t, "module example.com/app\ngo 1.24\nrequire example.com/lib v1.0.0\n")
	head := "package main\nimport _ \"example.com/lib/sub\"\n"
	rr.files["main.go"] = head + "var X = `" + strings.Repeat("x", 3<<20) + "`\n"
	u := domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "example.com/lib", Version: "v2.0.0"}, Current: "v1.0.0", NewName: "example.com/lib/v2"}
	rr.open(u)
	run, job := rr.endedRun(domain.CISuccess)
	truncated := strings.Replace(rr.files["main.go"][:4096], "example.com/lib/sub", "example.com/lib/v2/sub", 1)
	report := ports.DepsReport{Files: []ports.DepsFile{{Path: "go.mod", Content: []byte("module example.com/app\ngo 1.24\nrequire example.com/lib/v2 v2.0.0\n")}, {Path: "main.go", Content: []byte(truncated)}}}
	err := rr.b.CheckDepsReport(context.Background(), run, job, report)
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	require.ErrorContains(t, err, "main.go")
	require.ErrorContains(t, err, "larger than")
}

// An unchanged go.sum is not read at all, whatever its size.
func TestBernardCheckDepsReportIgnoresUnchangedGoSum(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.files["go.sum"] = strings.Repeat("x", 3<<19) // 1.5 MiB, over the manifest limit
	run, job := rr.endedRun(domain.CISuccess)
	report := ports.DepsReport{Files: []ports.DepsFile{{Path: "go.mod", Content: []byte(goModText("go 1.24", "", textNew))}}}
	require.NoError(t, rr.b.CheckDepsReport(context.Background(), run, job, report))
}

// Open pushes the manifest bump (and the server-side updates) on the batch
// branch at the tip and opens a draft merge request before the runner job.
func TestBernardOpenPushesDraftBump(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	got := rr.open(goUpdate(), actionUpdate())

	b := got.Base()
	assert.Equal(t, domain.DepsApplying, b.State)
	assert.Equal(t, "bernard/deps", b.Branch)
	assert.Equal(t, oid("d"), b.Head)
	assert.Equal(t, oid("d"), rr.branches["bernard/deps"])
	require.Len(t, rr.trees, 1)
	assert.Equal(t, map[domain.TreePath][]byte{
		mustPath(t, "go.mod"): []byte(goModText("go 1.24", "", textNew)), mustPath(t, botWorkflow): []byte("new"),
	}, rr.trees[0], "the go.mod bump and the action update, no go.sum")
	assert.Contains(t, rr.commits[0], "\nparent "+oid("a").String()+"\n")

	assert.EqualValues(t, 7, b.MR)
	mr := rr.mr(7)
	assert.Equal(t, "WIP: build(deps): update 2 dependencies", mr.Title.String())
	assert.True(t, mr.IsDraft())
	assert.Equal(t, "bernard/deps", mr.Source)
	assert.Equal(t, "bernard", domain.AuthorName(rr.creator))
	assert.Equal(t, oid("a").String(), rr.started.Sha, "the job runs on the tip, not the draft")
}

func TestBernardRunSuccessMarksReady(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)

	snap := rr.snapshot()
	b := snap.Base()
	assert.Equal(t, domain.DepsIdle, b.State)
	assert.Equal(t, oid("e"), b.Head)
	assert.Equal(t, oid("e"), rr.branches["bernard/deps"], "moved from the draft head")
	assert.Contains(t, rr.commits[1], "\nparent "+oid("d").String()+"\n")
	assert.Equal(t, []int64{7}, rr.readied)
	mr := rr.mr(7)
	assert.False(t, mr.IsDraft())
	assert.Equal(t, "build(deps): update 1 dependency", mr.Title.String())
	assert.Contains(t, mr.Description.String(), "golang.org/x/text v0.20.0 \u2192 v0.21.0")
}

func TestBernardRunFailureKeepsDraft(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.end(&ports.DepsReport{Error: "go mod tidy failed\ngo: missing go.sum entry"}, domain.CIFailure)

	snap := rr.snapshot()
	b := snap.Base()
	assert.Equal(t, domain.DepsFailed, b.State)
	assert.Equal(t, "go mod tidy failed\ngo: missing go.sum entry", b.Error)
	assert.Equal(t, []string{"go get 'golang.org/x/text@v0.21.0'", "go mod tidy"}, b.Repro)
	assert.Equal(t, oid("d"), rr.branches["bernard/deps"], "the draft commit stays")
	assert.Empty(t, rr.readied)
	mr := rr.mr(7)
	assert.True(t, mr.IsDraft())
	assert.Contains(t, mr.Description.String(), "Bernard: update failed")
	assert.Contains(t, mr.Description.String(), "go: missing go.sum entry")
	assert.Contains(t, mr.Description.String(), "go get 'golang.org/x/text@v0.21.0'")
}

// CI holds the runs of the draft head while the dependency job runs: the
// record already names it when CI hears of the push.
func TestBernardHoldsDraftHead(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	var heldAtPush []bool
	rr.onPush = func(u domain.RefUpdate) {
		sha, err := domain.ParseObjectID(u.New)
		require.NoError(t, err)
		heldAtPush = append(heldAtPush, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", sha))
	}
	rr.open(goUpdate())
	assert.Equal(t, []bool{true}, heldAtPush, "the draft push is held")
	assert.True(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("d")))
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("a")), "another head")
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "main", oid("d")), "another branch")

}

// CI plans a push late: the draft head event, planned after the run failed,
// still starts no normal run.
func TestBernardDraftHeadHeldAfterFailure(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.end(&ports.DepsReport{Error: "tidy failed"}, domain.CIFailure)
	assert.True(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("d")), "a failed draft never starts normal CI")
}

// The draft head event, planned after the final commit replaced it, starts
// no normal run.
func TestBernardDraftHeadHeldAfterSuccess(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)
	assert.True(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("d")), "the obsolete draft")
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("e")), "the final head")
	snap := rr.snapshot()
	assert.Equal(t, []domain.ObjectID{oid("d")}, draftShas(snap.Base().Drafts), "final commits are not recorded")
}

func draftShas(ds []domain.DepDraft) []domain.ObjectID {
	var out []domain.ObjectID
	for _, d := range ds {
		out = append(out, d.Sha)
	}
	return out
}

func TestBernardFinalCommitNotHeld(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	var heldAtPush []bool
	rr.onPush = func(u domain.RefUpdate) {
		sha, err := domain.ParseObjectID(u.New)
		require.NoError(t, err)
		heldAtPush = append(heldAtPush, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", sha))
	}
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)
	assert.Equal(t, []bool{false}, heldAtPush, "CI runs the final commit normally")
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("e")))
}

// The final tree equals the draft: no new commit, the held draft head is
// released instead.
func TestBernardFinalWithoutNewCommitReleasesTheHold(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	hold := &releaseRecorder{}
	rr.b.SetHoldForTest(hold)
	rr.open(goUpdate())
	rr.git.ExpectedCalls = slices.DeleteFunc(rr.git.ExpectedCalls, func(c *mock.Call) bool { return c.Method == "CommitTree" })
	rr.git.EXPECT().CommitTree(mock.Anything, testRepoID(rr.repo.String()), oid("d")).Return(oid("b"), nil) // the draft tree is the final tree
	rr.end(goReport(goModText("go 1.24", "", textNew), rr.files["go.sum"]), domain.CISuccess)
	assert.Len(t, rr.commits, 1, "nothing new")
	snap := rr.snapshot()
	assert.Equal(t, domain.DepsIdle, snap.Base().State)
	assert.Equal(t, []domain.ObjectID{oid("d")}, hold.released)
	assert.Equal(t, []bool{true}, hold.created, "the draft created the branch: its creation is replayed")
	assert.Empty(t, snap.Base().Drafts, "the released head is no longer a draft")
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("d")), "the released head runs normally")
	assert.False(t, rr.mr(7).IsDraft())
}

type releaseRecorder struct {
	released []domain.ObjectID
	created  []bool
}

func (h *releaseRecorder) ReleaseHold(_ context.Context, _ domain.RepoName, _ domain.RepoID, _ string, sha domain.ObjectID, created bool) error {
	h.released = append(h.released, sha)
	h.created = append(h.created, created)
	return nil
}

func TestBernardHumanPushAdopts(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.startWatch()
	// Another branch, and a push of Bernard's own head, change nothing.
	rr.events <- domain.PushEvent{Repo: rr.repo, RepoID: rr.rec.RepoID, Updates: []domain.RefUpdate{{Ref: "refs/heads/other", Old: domain.ZeroOID, New: oid("5").String()}}}
	rr.events <- domain.PushEvent{Repo: rr.repo, RepoID: rr.rec.RepoID, Updates: []domain.RefUpdate{{Ref: "refs/heads/bernard/deps", Old: oid("a").String(), New: oid("d").String()}}}
	rr.mu.Lock()
	rr.branches["bernard/deps"] = oid("5")
	rr.mu.Unlock()
	rr.events <- domain.PushEvent{Repo: rr.repo, RepoID: rr.rec.RepoID, Updates: []domain.RefUpdate{{Ref: "refs/heads/bernard/deps", Old: oid("d").String(), New: oid("5").String()}}}
	// The description is edited after the record is saved: wait for both.
	require.Eventually(t, func() bool {
		return rr.snapshot().Batches[0].Adopted && strings.Contains(rr.mr(7).Description.String(), "changed by hand")
	}, 5*time.Second, 5*time.Millisecond)
	assert.False(t, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", oid("d")))

	// The MR ends: the branch is Bernard's again.
	rr.runs.EXPECT().CancelDepsRun(mock.Anything, rr.rec.RepoID, int64(runnerRunID)).Return(nil).Maybe() // before the event that calls it
	rr.events <- domain.MergeRequestClosed{RepoID: rr.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: rr.repo, Number: 7}}
	require.Eventually(t, func() bool { return !rr.snapshot().Batches[0].Adopted }, 5*time.Second, 5*time.Millisecond)
}

func TestBernardAdoptedBranchNotRewritten(t *testing.T) {
	t.Run("job success only refreshes the body", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.open(goUpdate())
		rr.mu.Lock()
		rr.branches["bernard/deps"] = oid("5") // a human push Bernard has not heard of: the CAS tells
		rr.mu.Unlock()
		goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.21.0")
		rr.end(goReport(goMod, goSum), domain.CISuccess)
		snap := rr.snapshot()
		assert.True(t, snap.Base().Adopted)
		assert.Equal(t, domain.DepsIdle, snap.Base().State)
		assert.Equal(t, oid("5"), rr.branches["bernard/deps"], "not rewritten")
		assert.Len(t, rr.commits, 1)
		assert.Empty(t, rr.readied, "the title is the human's")
		assert.Contains(t, rr.mr(7).Description.String(), "changed by hand")

		_, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, "", snap.Base().Refs())
		require.ErrorIs(t, err, domain.ErrPreconditionFailed)
		require.ErrorContains(t, err, "the branch was changed by hand")
		assert.Equal(t, 1, rr.starts)
	})
	t.Run("Open finds the branch moved", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		rr.rec.Base().Head, rr.rec.Base().MR = oid("d"), 7
		rr.branches["bernard/deps"] = oid("5")
		rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
		_, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, "", []domain.DepRef{goUpdate().DepRef})
		require.ErrorContains(t, err, "the branch was changed by hand")
		assert.True(t, rr.snapshot().Batches[0].Adopted)
		assert.Equal(t, domain.DepsIdle, rr.snapshot().Batches[0].State)
		assert.Zero(t, rr.starts)
		assert.Empty(t, rr.commits)
	})
}

// A drafted batch whose branch a human took gets no run: it settles Idle
// and only its description changes.
func TestBernardRunStepSkipsAnAdoptedBranch(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*runnerRig)
	}{
		{"marked adopted", func(rr *runnerRig) { rr.rec.Base().Adopted = true }},
		{"branch moved", func(rr *runnerRig) { rr.branches["bernard/deps"] = oid("5") }},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
			_, err := rr.b.WriteDraftForTest(t.Context(), rr.repo, "")
			require.NoError(t, err)
			require.Equal(t, domain.DepsDrafted, rr.rec.Base().State)
			c.setup(rr)
			rr.b.Drain(t.Context())
			assert.Zero(t, rr.starts, "no run")
			assert.Equal(t, domain.DepsIdle, rr.rec.Base().State)
			assert.True(t, rr.rec.Base().Adopted)
			assert.True(t, rr.mr(7).IsDraft(), "the title is left alone")
			assert.Contains(t, rr.mr(7).Description.String(), "changed by hand")
		})
	}
}

// A failure of a batch adopted while its run went keeps the failure and
// only refreshes the description.
func TestBernardFailureOfAnAdoptedBatchEditsOnlyTheDescription(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.mu.Lock()
	rr.rec.Base().Adopted = true
	rr.mu.Unlock()
	edits := len(rr.edits)
	rr.end(&ports.DepsReport{Error: "tidy failed"}, domain.CIFailure)
	snap := rr.snapshot()
	assert.Equal(t, domain.DepsFailed, snap.Base().State)
	assert.Equal(t, "tidy failed", snap.Base().Error)
	require.Len(t, rr.edits, edits+1)
	assert.Nil(t, rr.edits[edits].Title, "description only")
	assert.Contains(t, rr.mr(7).Description.String(), "changed by hand")
	assert.Contains(t, rr.mr(7).Description.String(), "tidy failed")
}

// When the draft cannot be marked ready, the record does not say the merge
// request holds the versions: the batch fails and can be retried.
func TestBernardMarkReadyFailureIsRetryable(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.openRig.mrs.ExpectedCalls = slices.DeleteFunc(rr.openRig.mrs.ExpectedCalls, func(c *mock.Call) bool { return c.Method == "MarkReady" })
	rr.openRig.mrs.EXPECT().MarkReady(mock.Anything, mock.Anything, rr.repo, int64(7)).Return(domain.MergeRequest{}, errors.New("store down"))
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)
	snap := rr.snapshot()
	assert.Equal(t, domain.DepsFailed, snap.Base().State)
	assert.Contains(t, snap.Base().Error, "mark !7 ready: store down")
	assert.True(t, rr.mr(7).IsDraft())
	assert.Equal(t, oid("d"), rr.branches["bernard/deps"], "the branch did not move")
}

// A move of the branch that fails without a conflict leaves no head that the
// next attempt would take for a human's.
func TestBernardTransientMoveFailureDoesNotAdopt(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.moveErr = errors.New("disk full")
	rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
	_, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, "", []domain.DepRef{goUpdate().DepRef})
	require.Error(t, err)
	snap := rr.snapshot()
	assert.False(t, snap.Base().Adopted)
	assert.Zero(t, snap.Base().Pending, "the failed move is rolled back")
	assert.Zero(t, snap.Base().Head)

	rr.open(goUpdate())
	snap = rr.snapshot()
	assert.False(t, snap.Base().Adopted, "the retry is Bernard's")
	assert.Equal(t, oid("e"), snap.Base().Head)
	assert.Equal(t, oid("e"), rr.branches["bernard/deps"])
	assert.Equal(t, 1, rr.starts)
}

// A crash after the pending head was recorded: the next step settles it
// against the branch.
func TestBernardResumesPendingPublication(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tip     domain.ObjectID // the branch; zero for none
		adopted bool
		head    domain.ObjectID
	}{
		{"moved", oid("5"), false, oid("5")},
		{"not moved", oid("4"), false, oid("4")},
		{"moved by a human", oid("6"), true, oid("4")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			up := goUpdate()
			rr.rec.Batches = []domain.DepBatch{{
				Updates: []domain.DepUpdate{up}, RunUpdates: []domain.DepUpdate{up}, MRUpdates: []domain.DepUpdate{up}, MRVersions: []domain.DepRef{up.DepRef},
				MR: 7, State: domain.DepsDrafted, Branch: "bernard/deps", Head: oid("4"), Pending: oid("5"), PendingPrev: oid("4"),
			}}
			rr.mrs[7] = domain.MergeRequest{Repo: rr.repo, Number: 7, State: domain.MRStateOpen, Source: "bernard/deps", Target: "main"}
			rr.branches["bernard/deps"] = tc.tip
			rr.b.Drain(t.Context())
			snap := rr.snapshot()
			assert.Equal(t, tc.adopted, snap.Base().Adopted)
			assert.Equal(t, tc.head, snap.Base().Head)
			assert.Zero(t, snap.Base().Pending)
			if tc.adopted {
				assert.Zero(t, rr.starts, "a human's branch gets no run")
			} else {
				assert.Equal(t, 1, rr.starts, "the draft resumes: its run starts")
			}
		})
	}
}

// A merge request from before heads were recorded: a push to its branch is
// a human's.
func TestBernardUnknownHeadHumanPushAdopts(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.rec.Batches = []domain.DepBatch{{Updates: []domain.DepUpdate{goUpdate()}, MR: 7}}
	rr.mrs[7] = domain.MergeRequest{Repo: rr.repo, Number: 7, State: domain.MRStateOpen, Source: "bernard/deps", Target: "main"}
	rr.startWatch()
	rr.events <- domain.PushEvent{Repo: rr.repo, RepoID: rr.rec.RepoID, Updates: []domain.RefUpdate{{Ref: "refs/heads/bernard/deps", Old: oid("4").String(), New: oid("5").String()}}}
	require.Eventually(t, func() bool { s := rr.snapshot(); return s.Base().Adopted }, 5*time.Second, 5*time.Millisecond)
}

// With no head recorded, an existing branch is rewritten only from a Bernard
// tip.
func TestBernardUnknownHeadBranch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		author domain.Signature
		bot    bool
	}{
		{"human tip", domain.Signature{Name: "Alice", Email: "alice@example.com"}, false},
		{"Bernard tip", domain.Signature{Name: "Bernard", Email: "bernard@forge.test"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			rr.branches["bernard/deps"] = oid("5")
			rr.git.EXPECT().ListRange(mock.Anything, testRepoID(rr.repo.String()), domain.ObjectID{}, oid("5"), 1).Return([]domain.Commit{{ID: oid("5"), Author: tc.author}}, false, nil)
			rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
			_, err := rr.b.OpenNow(t.Context(), domain.Owner(), rr.repo, "", []domain.DepRef{goUpdate().DepRef})
			snap := rr.snapshot()
			if !tc.bot {
				require.Error(t, err)
				assert.True(t, snap.Base().Adopted)
				assert.Equal(t, oid("5"), rr.branches["bernard/deps"], "not overwritten")
				assert.Empty(t, rr.commits)
				return
			}
			require.NoError(t, err)
			assert.False(t, snap.Base().Adopted)
			assert.Equal(t, oid("d"), rr.branches["bernard/deps"])
			assert.Equal(t, oid("d"), snap.Base().Head)
			assert.Contains(t, rr.commits[0], "parent "+oid("a").String())
		})
	}
}

// A move that reports an error after the ref moved (a cancelled context after
// update-ref) is a move: the head is promoted, nothing is adopted.
func TestBernardMoveErrorAfterTheRefMovedPromotes(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.movedErr = context.Canceled
	rr.open(goUpdate())
	snap := rr.snapshot()
	assert.False(t, snap.Base().Adopted)
	assert.Equal(t, oid("d"), snap.Base().Head)
	assert.Zero(t, snap.Base().Pending)
	assert.Equal(t, 1, rr.starts, "the draft goes on to its run")
}

// A record from before the draft heads were kept, applying: CI planning the
// final commit after its head is recorded and before the batch goes Idle runs
// it normally.
func TestBernardLegacyApplyingFinalHeadNotHeld(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	rr.mu.Lock()
	rr.rec.Base().Drafts = nil
	rr.mu.Unlock()
	var heldAtPush []bool
	var stateAtPush []domain.DepsState
	rr.onPush = func(u domain.RefUpdate) {
		sha, err := domain.ParseObjectID(u.New)
		require.NoError(t, err)
		heldAtPush = append(heldAtPush, rr.b.Held(t.Context(), rr.rec.RepoID, "bernard/deps", sha))
		snap := rr.snapshot()
		stateAtPush = append(stateAtPush, snap.Base().State)
	}
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)
	assert.Equal(t, []domain.DepsState{domain.DepsApplying}, stateAtPush, "CI plans before the Idle write")
	assert.Equal(t, []bool{false}, heldAtPush, "the final head is never held")
}

func TestBernardCompletedJobDoesNotAdoptAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	replacement := rr.snapshot()
	replacement.RepoID = domain.NewRepoID()
	rr.git.ExpectedCalls = slices.DeleteFunc(rr.git.ExpectedCalls, func(c *mock.Call) bool {
		return c.Method == "BranchHead" && c.Arguments[2] != "main"
	})
	rr.git.EXPECT().BranchHead(mock.Anything, testRepoID(rr.repo.String()), "bernard/deps").RunAndReturn(func(context.Context, domain.RepoID, string) (domain.ObjectID, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		rr.rec = cloneDeps(replacement)
		return oid("f"), nil
	}).Once()
	rr.end(goReport(goModText("go 1.24", "", textNew), rr.files["go.sum"]), domain.CISuccess)
	assert.Equal(t, replacement, rr.snapshot())
	assert.Len(t, rr.commits, 1, "only the original draft commit")
	assert.True(t, rr.mr(7).IsDraft())
}

func TestBernardDraftMetadataRejectsReplacementAfterBranchMove(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.rec.Base().Updates = []domain.DepUpdate{goUpdate()}
	replacement := rr.snapshot()
	replacement.RepoID = domain.NewRepoID()
	// The draft MR is created after the branch moves, but before its number
	// is recorded. Replace the repo at that boundary, keeping the batch key.
	rr.openRig.mrs.ExpectedCalls = slices.DeleteFunc(rr.openRig.mrs.ExpectedCalls, func(c *mock.Call) bool { return c.Method == "Create" })
	rr.openRig.mrs.EXPECT().Create(mock.Anything, mock.Anything, rr.repo, mock.Anything).RunAndReturn(func(context.Context, domain.Principal, domain.RepoName, ports.CreateMergeRequestParams) (domain.MergeRequest, error) {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		assert.Equal(t, oid("d"), rr.branches["bernard/deps"])
		rr.rec = cloneDeps(replacement)
		return domain.MergeRequest{Number: 7}, nil
	}).Once()
	_, err := rr.b.WriteDraftForTest(t.Context(), rr.repo, "")
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, replacement, rr.snapshot())
}

// swapAt replaces the record with replacement, once, at the step op.
func (rr *runnerRig) swapAt(op string, replacement domain.RepoDeps) {
	done := false
	rr.at = func(got string) {
		if got == op && !done {
			done = true
			rr.rec = cloneDeps(replacement)
		}
	}
}

// replaceAt replaces the record, once, at the step op, with the record as it
// is then under a new repository identity, and returns a func that gives that
// replacement.
func (rr *runnerRig) replaceAt(op string) func() domain.RepoDeps {
	var replacement domain.RepoDeps
	done := false
	rr.at = func(got string) {
		if got == op && !done {
			done = true
			replacement = cloneDeps(rr.rec)
			replacement.RepoID = domain.NewRepoID()
			rr.rec = cloneDeps(replacement)
		}
	}
	return func() domain.RepoDeps {
		rr.mu.Lock()
		defer rr.mu.Unlock()
		require.True(rr.t, done, "the record was replaced at "+op)
		return cloneDeps(replacement)
	}
}

// drafted leaves the batch of rr Drafted on its draft head "d", waiting for a
// run slot, and returns the same record under a new repository identity.
func (rr *runnerRig) drafted(mrUpdates ...domain.DepUpdate) domain.RepoDeps {
	rr.t.Helper()
	rr.mu.Lock()
	defer rr.mu.Unlock()
	batch := rr.rec.Base()
	batch.Updates, batch.MRUpdates = []domain.DepUpdate{goUpdate()}, mrUpdates
	batch.MR, batch.Head, batch.State = 7, oid("d"), domain.DepsDrafted
	rr.branches["bernard/deps"] = oid("d")
	replacement := cloneDeps(rr.rec)
	replacement.RepoID = domain.NewRepoID()
	return replacement
}

// The run step of the queue starts no run for, and records none on, a
// repository replaced under the same name.
func TestBernardRunStepRejectsAReplacementAtStart(t *testing.T) {
	t.Run("before the run starts", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		replacement := rr.drafted(goUpdate())
		rr.swapAt("ListRunners", replacement) // runParams, before StartDepsRun
		err := rr.b.QueueStepForTest(t.Context(), rr.repo, "")
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.Zero(t, rr.starts, "no run for the replacement")
		assert.Equal(t, replacement, rr.snapshot())
	})
	t.Run("while the run starts", func(t *testing.T) {
		rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
		replacement := rr.drafted(goUpdate())
		rr.swapAt("StartDepsRun", replacement)
		rr.runs.EXPECT().CancelDepsRun(mock.Anything, rr.rec.RepoID, int64(runnerRunID)).Return(nil).Once()
		err := rr.b.QueueStepForTest(t.Context(), rr.repo, "")
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.Equal(t, 1, rr.starts)
		assert.Equal(t, replacement, rr.snapshot(), "the run is not recorded on the replacement")
	})
}

// An automatic batch whose draft no longer holds its versions goes back to
// Queued, but never on a repository replaced under the same name.
func TestBernardRunStepRequeueRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	stale := goUpdate()
	stale.Version = "v0.20.5"
	replacement := rr.drafted(stale)
	rr.swapAt("BranchHead bernard/deps", replacement) // runStep checks the branch, then re-queues
	err := rr.b.QueueStepForTest(t.Context(), rr.repo, "")
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, replacement, rr.snapshot(), "the replacement stays Drafted")
	assert.Zero(t, rr.starts)
}

// writeBranch checks the repository before each Git write and on the
// unchanged-tree shortcut: a replacement gets no object and no head.
func TestBernardWriteBranchRejectsAReplacement(t *testing.T) {
	gomod, err := domain.ParseTreePath("go.mod")
	require.NoError(t, err)
	changes := map[domain.TreePath][]byte{gomod: []byte(goModText("go 1.24", "", textNew))}
	for _, c := range []struct {
		name, at           string
		parent, old        domain.ObjectID
		sameTree           bool
		wantTrees, wantCom int
	}{
		{"before the tree is written", "BranchHead bernard/deps", oid("a"), oid("d"), false, 0, 0},
		{"before the commit is written", "WriteTree", oid("a"), oid("d"), false, 1, 0},
		{"on an unchanged tree", "CommitTree", oid("d"), oid("d"), true, 1, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			replacement := rr.drafted(goUpdate())
			rr.sameTree = c.sameTree
			rr.swapAt(c.at, replacement)
			_, _, err := rr.b.WriteBranchForTest(t.Context(), rr.repo, "", oid("a"), c.parent, c.old, changes)
			require.ErrorIs(t, err, domain.ErrNotFound)
			rr.mu.Lock()
			defer rr.mu.Unlock()
			assert.Len(t, rr.trees, c.wantTrees)
			assert.Len(t, rr.commits, c.wantCom)
			assert.Equal(t, oid("d"), rr.branches["bernard/deps"])
			assert.Equal(t, replacement, cloneDeps(rr.rec))
		})
	}
}

// ensureMR checks the repository between reading the merge request and
// changing it: a replacement's merge requests are neither readied, edited nor
// created.
func TestBernardEnsureMRRejectsAReplacement(t *testing.T) {
	ready := domain.DepBatch{Updates: []domain.DepUpdate{goUpdate()}}
	draftTitle, err := domain.ParseMRTitle(domain.BotDraftTitle(ready))
	require.NoError(t, err)
	oldTitle, err := domain.ParseMRTitle("build(deps): an older subject")
	require.NoError(t, err)
	for _, c := range []struct {
		name, at string
		mr       *domain.MergeRequest // the stored merge request 7, nil for none
	}{
		{"before MarkReady", "MRGet", &domain.MergeRequest{Number: 7, State: domain.MRStateOpen, Title: draftTitle}},
		{"before Edit", "MRGet", &domain.MergeRequest{Number: 7, State: domain.MRStateOpen, Title: oldTitle}},
		{"before Create", "OpenBySource", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			replacement := rr.drafted(goUpdate())
			if c.mr != nil {
				rr.mrs[7] = *c.mr
			} else {
				rr.mu.Lock()
				rr.rec.Base().MR = 0
				replacement.Base().MR = 0
				rr.mu.Unlock()
			}
			rr.swapAt(c.at, replacement)
			_, err := rr.b.EnsureMRForTest(t.Context(), rr.repo, "", "main", false)
			require.ErrorIs(t, err, domain.ErrNotFound)
			assert.Equal(t, replacement, rr.snapshot())
			rr.openRig.mrs.AssertNumberOfCalls(t, "MarkReady", 0)
			rr.openRig.mrs.AssertNumberOfCalls(t, "Edit", 0)
			rr.openRig.mrs.AssertNumberOfCalls(t, "Create", 0)
		})
	}
}

// The queue adopts a branch a human moved only on the repository it read: a
// replacement is not marked adopted.
func TestBernardQueueAdoptionRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	replacement := rr.drafted(goUpdate())
	rr.branches["bernard/deps"] = oid("5") // a human's push
	rr.swapAt("BranchHead bernard/deps", replacement)
	err := rr.b.QueueStepForTest(t.Context(), rr.repo, "")
	require.ErrorIs(t, err, domain.ErrPreconditionFailed, "the branch was adopted")
	assert.Equal(t, replacement, rr.snapshot(), "the replacement is not adopted")
	assert.Zero(t, rr.starts)
	rr.openRig.mrs.AssertNumberOfCalls(t, "Edit", 0)
}

// pending leaves the batch of rr with a publication of "e" from "d" pending
// while a human moved its branch to "5", and returns the same record under a
// new repository identity.
func (rr *runnerRig) pending() domain.RepoDeps {
	rr.t.Helper()
	rr.drafted(goUpdate())
	rr.mu.Lock()
	defer rr.mu.Unlock()
	rr.rec.Base().Pending, rr.rec.Base().PendingPrev = oid("e"), oid("d")
	rr.branches["bernard/deps"] = oid("5")
	replacement := cloneDeps(rr.rec)
	replacement.RepoID = domain.NewRepoID()
	return replacement
}

// Settling a pending head a human moved adopts the branch, but only on the
// repository the record was read from.
func TestBernardSettlePendingAdoptionRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	replacement := rr.pending()
	rr.swapAt("Mutated", replacement) // the pending head is settled, the adoption follows
	// The record of the repository read is gone: the step ends without error.
	require.NoError(t, rr.b.QueueStepForTest(t.Context(), rr.repo, ""))
	assert.Equal(t, replacement, rr.snapshot(), "the replacement is not adopted")
	rr.openRig.mrs.AssertNumberOfCalls(t, "Edit", 0)
}

// The pending heads Start settles are those of the repositories listed: a
// replacement is neither settled nor adopted.
func TestBernardSettleAllPendingRejectsAReplacement(t *testing.T) {
	for _, c := range []struct{ name, at string }{
		{"before the settle", "BranchHead bernard/deps"},
		{"before the adoption", "Mutated"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
			replacement := rr.pending()
			rr.swapAt(c.at, replacement)
			rr.b.SettleAllPendingForTest(t.Context()) // the List of the rig holds the Drafted record
			assert.Equal(t, replacement, rr.snapshot())
			rr.openRig.mrs.AssertNumberOfCalls(t, "Edit", 0)
		})
	}
}

// A failed run is recorded only on the repository it ran for: a replacement
// read after the job's record is neither failed nor shown the failure.
func TestBernardFailedRunRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	replacement := rr.snapshot()
	replacement.RepoID = domain.NewRepoID()
	rr.swapAt("Get", replacement) // DepsJobEnded reads the record, then failRun writes
	edits := len(rr.edits)
	rr.end(&ports.DepsReport{Error: "go get: boom"}, domain.CIFailure)
	assert.Equal(t, replacement, rr.snapshot(), "the replacement stays Applying")
	assert.Len(t, rr.edits, edits)
}

// The draft of a failed run is refreshed only while the repository is still
// the one the failure was recorded on.
func TestBernardFailedRunDraftRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	var replacement domain.RepoDeps
	done := false
	rr.at = func(op string) {
		if op == "MRGet" && !done { // refreshDraft reads the draft after the failure is recorded
			done = true
			replacement = cloneDeps(rr.rec)
			replacement.RepoID = domain.NewRepoID()
			rr.rec = cloneDeps(replacement)
		}
	}
	edits := len(rr.edits)
	rr.end(&ports.DepsReport{Error: "go get: boom"}, domain.CIFailure)
	require.True(t, done, "the draft was read")
	snap := rr.snapshot()
	assert.Equal(t, replacement, snap)
	assert.Equal(t, domain.DepsFailed, snap.Base().State, "the failure was recorded before the swap")
	assert.Len(t, rr.edits, edits, "the replacement's merge request is not edited")
}

// A failed queue step is recorded only on the repository it ran for.
func TestBernardQueueFailureRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	replacement := rr.drafted(goUpdate())
	rr.runners = nil                      // the run step fails: no runner
	rr.swapAt("ListRunners", replacement) // the failure is recorded after
	err := rr.b.QueueStepForTest(t.Context(), rr.repo, "")
	require.ErrorIs(t, err, domain.ErrPreconditionFailed)
	assert.Equal(t, replacement, rr.snapshot(), "the replacement does not fail")
	assert.Empty(t, rr.edits)
}

// The final write of a publication records the merge request and the head
// only on the repository the commit was published for.
func TestBernardPublishFinalWriteRejectsAReplacement(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.open(goUpdate())
	replacement := rr.replaceAt("OnPush") // the branch moved and its head was recorded
	goMod, goSum := goModText("go 1.24", "", textNew), sumLine("golang.org/x/text", "v0.20.0")+sumLine("golang.org/x/text", "v0.21.0")
	rr.end(goReport(goMod, goSum), domain.CISuccess)
	got, want := rr.snapshot(), replacement()
	assert.Equal(t, want, got, "the replacement stays Applying")
	assert.Equal(t, domain.DepsApplying, got.Base().State)
}

// The head a branch move records is recorded only on the repository whose
// branch moved: a replacement keeps its pending head.
func TestBernardMoveBranchSettleRejectsAReplacement(t *testing.T) {
	gomod, err := domain.ParseTreePath("go.mod")
	require.NoError(t, err)
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.drafted(goUpdate())
	replacement := rr.replaceAt("UpdateBranch") // after the pending head was written
	head, moved, err := rr.b.WriteBranchForTest(t.Context(), rr.repo, "", oid("a"), oid("a"), oid("d"), map[domain.TreePath][]byte{gomod: []byte("x")})
	require.NoError(t, err, "the move happened: the failed record of the head is only logged")
	require.True(t, moved)
	want := replacement()
	assert.Equal(t, head, want.Base().Pending, "the replacement was taken with the pending head")
	assert.Equal(t, want, rr.snapshot(), "its pending head is not promoted")
}

func TestBernardStartsGeneratedJobWithoutKnownRunner(t *testing.T) {
	rr := newRunnerRig(t, goModText("go 1.24", "", textOld))
	rr.runners = nil
	rr.rec.Generate = &domain.DependencyGenerate{Command: "make generate", Paths: []string{"docs/*.md"}}
	rr.open(goUpdate())
	require.Equal(t, 1, rr.starts)
	assert.Equal(t, rr.rec.Generate, rr.started.Job.Generate)
	assert.Equal(t, domain.DepsApplying, rr.rec.Base().State)
}
