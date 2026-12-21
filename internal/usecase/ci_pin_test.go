// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/cilogs"
	"bnema.dev/ermite/internal/adapters/cisummaries"
	"bnema.dev/ermite/internal/adapters/eventbus"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// Run creation is pinned to the repository its trigger is for (#151): a
// repository deleted and created again under the name between the trigger and
// the creation of the run gets no run. The same triggers on the repository as
// it is still create their run: the pin never rejects the current repository.

const pinWorkflowPath = ".github/workflows/pin.yml"

const pinWorkflow = `name: pin
on:
  push:
  pull_request:
  workflow_dispatch:
  schedule:
    - cron: "* * * * *"
  workflow_run:
    workflows: [ci]
jobs:
  j:
    runs-on: linux
    steps:
      - run: 'true'
`

// Where the rig replaces the repository: the first call of the named mock.
const (
	swapNone  = ""
	swapBlob  = "blob"  // Reader.OpenBlob: the workflow file is read
	swapRange = "range" // MergeGit.ListRange: the head commit is read
)

type pinRig struct {
	t      *testing.T
	ctx    context.Context
	store  *kvstore.Store
	ci     *usecase.CI
	repo   domain.RepoName
	old    domain.RepoID // the repository the trigger is for
	now    domain.RepoID // the repository under the name, after a swap
	tip    domain.ObjectID
	swapAt string
	mrs    *mocks.MergeRequestStore
	// ignored are runs the test stored itself, not made by the trigger.
	ignored map[int64]bool
}

type pinOpts struct {
	swapAt string
	// noReader: the Reader has no expectation, so that any read of the
	// workflow files fails the test.
	noReader bool
	pulls    bool
}

func newPinRig(t *testing.T, o pinOpts) *pinRig {
	t.Helper()
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(context.Background()) })
	r := &pinRig{t: t, ctx: ctx, store: store, repo: name(t, "proj"), old: domain.NewRepoID(), tip: oid("a"), swapAt: o.swapAt}
	r.now = r.old
	require.NoError(t, store.Create(ctx, domain.Repo{ID: r.old, Name: r.repo, Visibility: domain.VisibilityPrivate, CreatedAt: now}))

	repos := mocks.NewGitRepos(t)
	repos.EXPECT().DefaultBranch(mock.Anything, mock.Anything).Return("main", true, nil).Maybe() // the old repository or its replacement
	repos.EXPECT().HeadBranch(mock.Anything, mock.Anything).Return("main", nil).Maybe()
	git := mocks.NewMergeGit(t)
	git.EXPECT().BranchHead(mock.Anything, r.old, mock.Anything).Return(r.tip, nil).Maybe()
	git.EXPECT().IsAncestor(mock.Anything, r.old, mock.Anything, mock.Anything).Return(true, nil).Maybe()
	git.EXPECT().CommitTree(mock.Anything, r.old, mock.Anything).Return(oid("e"), nil).Maybe()
	git.EXPECT().MergeBase(mock.Anything, r.old, mock.Anything, mock.Anything).Return(r.tip, nil).Maybe()
	git.EXPECT().ListRange(mock.Anything, r.old, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(context.Context, domain.RepoID, domain.ObjectID, domain.ObjectID, int) ([]domain.Commit, bool, error) {
			r.hit(swapRange)
			return []domain.Commit{{ID: r.tip, Message: "change"}}, false, nil
		}).Maybe()
	diff := mocks.NewCIGit(t)
	diff.EXPECT().ChangedPaths(mock.Anything, r.old, mock.Anything, mock.Anything, mock.Anything).Return([]string{"a"}, false, nil).Maybe()
	reader := mocks.NewRepoReader(t)
	if !o.noReader {
		// Every read is of the repository the trigger is for, even once replaced.
		reader.EXPECT().ResolveRevision(mock.Anything, r.old, mock.Anything).
			Return(domain.ResolvedRevision{Ref: "refs/heads/main", CommitID: r.tip}, nil).Maybe()
		reader.EXPECT().GetTree(mock.Anything, r.old, mock.Anything, mock.Anything, false).Return(domain.Tree{Entries: []domain.TreeEntry{{
			Name: "pin.yml", Path: pinWorkflowPath, Kind: domain.EntryFile, Size: int64(len(pinWorkflow)),
		}}}, nil).Maybe()
		reader.EXPECT().OpenBlob(mock.Anything, r.old, mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, domain.RepoID, domain.Revision, domain.TreePath) (domain.BlobInfo, io.ReadCloser, error) {
				r.hit(swapBlob)
				return domain.BlobInfo{Size: int64(len(pinWorkflow))}, io.NopCloser(strings.NewReader(pinWorkflow)), nil
			}).Maybe()
	}
	cfg := usecase.CIConfig{
		Store: store.CI(), WorkflowState: store.CI(), Logs: cilogs.New(t.TempDir()), Summaries: cisummaries.New(t.TempDir()), Meta: store,
		Repos: repos, Reader: reader, Git: git, Diff: diff, Bus: eventbus.New(), Clock: &fakeClock{t: now},
		Owner: "owner", PublicURL: "https://forge.test",
	}
	if o.pulls {
		r.mrs = mocks.NewMergeRequestStore(t)
		cfg.MRs, cfg.Pull = r.mrs, mocks.NewPullGit(t)
	}
	r.ci = usecase.NewCI(ctx, cfg)
	t.Cleanup(func() { r.ci.Close(context.Background()) })
	_, err = r.ci.Register(ctx, domain.Root(), ports.RegisterRunnerParams{Name: "alpha", Labels: []string{"linux"}, Isolation: domain.CIIsolationVM, Arch: "x64", OS: "linux"})
	require.NoError(t, err)
	return r
}

// hit replaces the repository on the first call of the mock named at.
func (r *pinRig) hit(at string) {
	if at != r.swapAt || r.now != r.old {
		return
	}
	r.replace()
}

// replace deletes the repository and creates another under its name.
func (r *pinRig) replace() {
	r.t.Helper()
	r.now = domain.NewRepoID()
	require.NoError(r.t, deleteNamed(context.WithoutCancel(r.ctx), r.store, r.repo))
	require.NoError(r.t, r.store.Create(context.WithoutCancel(r.ctx), domain.Repo{ID: r.now, Name: r.repo, Visibility: domain.VisibilityPrivate, CreatedAt: now.Add(time.Second)}))
}

// runs returns the runs under the name, with the repository each is stored in.
func (r *pinRig) runs() map[int64]domain.RepoID {
	r.t.Helper()
	cur := r.now // the repository under the name: the replacement once swapped
	if cur == "" {
		cur = r.old
	}
	ids, err := r.store.CI().RunIDs(r.ctx, cur)
	require.NoError(r.t, err)
	out := map[int64]domain.RepoID{}
	for _, id := range ids {
		if r.ignored[id] {
			continue
		}
		src, err := r.store.CI().GetRunSource(r.ctx, id)
		require.NoError(r.t, err)
		out[id] = src.RepoID
	}
	return out
}

// check asserts that the trigger made one run in the repository it is for,
// or, when the repository was replaced, none in the replacement.
func (r *pinRig) check(replaced bool) {
	r.t.Helper()
	runs := r.runs()
	if replaced {
		require.NotEqual(r.t, r.old, r.now, "the repository was replaced")
		assert.Empty(r.t, runs, "no run in the replacement")
		return
	}
	require.Len(r.t, runs, 1, "the current repository gets its run")
	for _, id := range runs {
		assert.Equal(r.t, r.old, id)
	}
}

func pinCases(t *testing.T, swapAt string, fn func(t *testing.T, r *pinRig) error) {
	t.Helper()
	for _, replaced := range []bool{false, true} {
		name := "current"
		if replaced {
			name = "replaced"
		}
		t.Run(name, func(t *testing.T) {
			o := pinOpts{swapAt: swapNone, pulls: true}
			if replaced {
				o.swapAt = swapAt
			}
			r := newPinRig(t, o)
			err := fn(t, r)
			if replaced {
				// The dispatch caller is told; the asynchronous triggers drop it.
				if err != nil {
					require.ErrorIs(t, err, domain.ErrNotFound)
				}
			} else {
				require.NoError(t, err)
			}
			r.check(replaced)
		})
	}
}

// A push, a merge and a released hold queue a trigger with the ID of the
// repository they moved; the repository is replaced while the trigger is
// planned, after it was read, and before the run is stored.
func TestRunCreationIsPinnedForQueuedPushTriggers(t *testing.T) {
	for _, via := range []string{"push", "merge", "release"} {
		t.Run(via, func(t *testing.T) {
			pinCases(t, swapBlob, func(t *testing.T, r *pinRig) error {
				r.mrs.EXPECT().OpenByTarget(mock.Anything, r.old, mock.Anything, mock.Anything).Return(nil, false, nil).Maybe()
				r.mrs.EXPECT().OpenBySource(mock.Anything, r.old, mock.Anything, mock.Anything).Return(nil, false, nil).Maybe()
				up := []domain.RefUpdate{{Ref: "refs/heads/main", Old: oid("b").String(), New: r.tip.String()}}
				switch via {
				case "push":
					r.ci.OnPush(r.ctx, r.repo, r.old, up, domain.Root())
				case "merge":
					r.ci.OnMerge(r.ctx, r.repo, r.old, up, domain.Root())
				case "release":
					require.NoError(t, r.ci.ReleaseHold(r.ctx, r.repo, r.old, "main", r.tip, false))
				}
				r.ci.PlanQueuedPush()
				return nil
			})
		})
	}
}

// A push trigger queued for a repository that is replaced before it is
// planned reads nothing of the replacement: no workflow file is read.
func TestQueuedPushOfAReplacedRepositoryIsDropped(t *testing.T) {
	r := newPinRig(t, pinOpts{noReader: true})
	r.ci.OnPush(r.ctx, r.repo, r.old, []domain.RefUpdate{{Ref: "refs/heads/main", Old: oid("b").String(), New: r.tip.String()}}, domain.Root())
	r.replace()
	r.ci.PlanQueuedPush() // a read of the replacement's workflows fails the Reader mock
	r.check(true)
}

// The pull_request activity carries the repository of the merge request, from
// the opening and from the synchronize a push makes.
func TestRunCreationIsPinnedForPullRequestEvents(t *testing.T) {
	for _, via := range []string{"opened", "synchronize"} {
		t.Run(via, func(t *testing.T) {
			pinCases(t, swapBlob, func(t *testing.T, r *pinRig) error {
				mr := domain.MergeRequest{Repo: r.repo, Number: 1, Source: "feat", Target: "main", State: domain.MRStateOpen, HeadID: r.tip}
				r.mrs.EXPECT().Get(mock.Anything, r.old, mr.Number).Return(mr, nil).Maybe()
				// An agent: its activity is not trusted, so no record is read for it.
				agent := domain.TokenPrincipal(domain.Token{ID: "agent", Scopes: []domain.Scope{domain.ScopeRepoRead, domain.ScopeMRWrite}})
				switch via {
				case "opened":
					r.ci.OnPullRequest(r.ctx, r.repo, r.old, ports.PullRequestEvent{Number: mr.Number, Action: domain.PullOpened, Target: mr.Target, Head: r.tip, Base: oid("b")}, agent)
				case "synchronize":
					r.mrs.EXPECT().OpenByTarget(mock.Anything, r.old, mock.Anything, mock.Anything).Return(nil, false, nil).Once()
					r.mrs.EXPECT().OpenBySource(mock.Anything, r.old, []string{"feat"}, mock.Anything).Return([]int64{mr.Number}, false, nil).Once()
					// The push of the source: its own push trigger is not planned here.
					r.ci.OnPush(r.ctx, r.repo, r.old, []domain.RefUpdate{{Ref: "refs/heads/feat", Old: oid("b").String(), New: r.tip.String()}}, agent)
				}
				action, err := r.ci.StartQueuedPullRuns(r.ctx, mr)
				require.Equal(t, via, action)
				return err
			})
		})
	}
}

// A dispatch is pinned to the repository it resolved: replaced while its
// workflow is read, the caller gets not found and no run is stored.
func TestRunCreationIsPinnedForDispatch(t *testing.T) {
	pinCases(t, swapBlob, func(t *testing.T, r *pinRig) error {
		_, err := r.ci.DispatchWorkflow(r.ctx, domain.Root(), r.repo, ports.DispatchParams{WorkflowPath: pinWorkflowPath, Ref: "main"})
		return err
	})
}

// A schedule fires for the repository it read when the minute came; replaced
// while its head commit is read, it starts nothing.
func TestRunCreationIsPinnedForSchedule(t *testing.T) {
	pinCases(t, swapRange, func(t *testing.T, r *pinRig) error {
		return r.ci.ScheduleRepoForTest(r.ctx, domain.Repo{ID: r.old, Name: r.repo}, now)
	})
}

// A workflow_run is pinned to the repository of the run that triggered it.
func TestRunCreationIsPinnedForWorkflowRun(t *testing.T) {
	pinCases(t, swapRange, func(t *testing.T, r *pinRig) error {
		d, err := r.store.CI().CreateRun(r.ctx, r.repo, r.old, ".github/workflows/ci.yml", func(id, number int64) ports.CIRunDraft {
			return ports.CIRunDraft{
				Run: domain.CIRun{
					Repo: r.repo, ID: id, Number: number, Attempt: 1, WorkflowPath: ".github/workflows/ci.yml", WorkflowName: "ci", Name: "ci",
					Event: "push", Ref: "refs/heads/main", Sha: r.tip.String(), Status: domain.CICompleted, Conclusion: domain.CISuccess, CreatedAt: now,
				},
				Source: domain.CIRunSource{Repo: r.repo, GithubJSON: "{}"},
			}
		})
		require.NoError(t, err)
		r.ignored = map[int64]bool{d.Run.ID: true} // the triggering run is not the trigger's
		return r.ci.HandleRunEventForTest(r.ctx, r.old, d.Run, "completed")
	})
}

// The dependency run of Bernard is pinned to the repository Bernard read the
// batch from.
func TestRunCreationIsPinnedForDependencyRuns(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "current", true: "replaced"}[replaced], func(t *testing.T) {
			r := newPinRig(t, pinOpts{})
			if replaced {
				r.replace()
			}
			_, err := r.ci.StartDepsRun(r.ctx, ports.DepsRunParams{
				Repo: r.repo, RepoID: r.old, Ref: "refs/heads/main", Sha: r.tip.String(), Title: "build(deps): update 1 dependency",
				Job:   domain.CIDepsJob{GoVersion: "1.26.1", Details: []domain.CIDepsUpdate{{Ref: domain.DepRef{Ecosystem: domain.EcosystemGoMod, Name: "golang.org/x/text", Version: "v0.21.0"}}}},
				Label: "linux", Timeout: time.Minute,
			})
			if replaced {
				require.ErrorIs(t, err, domain.ErrNotFound)
			} else {
				require.NoError(t, err)
			}
			r.check(replaced)
		})
	}
}

// A repository renamed between the pass that listed it and the minute its
// schedule fires is still the one the schedule is for: the run is stored in
// it, under its new name.
func TestScheduleOfARepositoryRenamedSinceItWasListedFires(t *testing.T) {
	r := newPinRig(t, pinOpts{swapAt: swapNone, pulls: true})
	renamed := name(t, "proj-renamed")
	_, err := r.store.Rename(r.ctx, r.old, r.repo, renamed)
	require.NoError(t, err)
	require.NoError(t, r.ci.ScheduleRepoForTest(r.ctx, domain.Repo{ID: r.old, Name: r.repo}, now))
	ids, err := r.store.CI().RunIDs(r.ctx, r.old)
	require.NoError(t, err)
	require.Len(t, ids, 1, "the renamed repository gets its run")
	run, err := r.store.CI().GetRun(r.ctx, r.old, ids[0])
	require.NoError(t, err)
	assert.Equal(t, renamed, run.Repo, "under its current name")
}
