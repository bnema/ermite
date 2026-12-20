// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

const botWorkflow = ".github/workflows/ci.yml"

type openRig struct {
	t      *testing.T
	repo   domain.RepoName
	store  *mocks.DepsStore
	meta   *mocks.RepoMetaStore
	reader *mocks.RepoReader
	repos  *mocks.GitRepos
	git    *mocks.MergeGit
	signer *mocks.CommitSigner
	tips   *mocks.CIRefTipStore
	ci     *mocks.WorkflowTrigger
	mrs    *mocks.MergeRequestService
	mrst   *mocks.MergeRequestStore
	runs   *mocks.DepsRunner
	eco    *mocks.DepsEcosystem
	bus    *mocks.EventBus
	events chan domain.Event
	b      *usecase.Bernard

	mu        sync.Mutex
	rec       domain.RepoDeps
	ops       []string
	ignored   []domain.DepRef
	registers atomic.Int32
	registry  ports.DepsRegistry
	runners   []domain.CIRunner
	lister    *mocks.RunnerLister
	commit    []byte
	created   ports.CreateMergeRequestParams
	creator   domain.Principal
	tip       domain.CIRefTip
	branchOld domain.ObjectID
	branchNew domain.ObjectID
	pushed    []domain.RefUpdate
	pusher    domain.Principal
	// at, when set, is called under mu at each step the rig sees ("ListRunners",
	// "Get" after a store read, "Mutated" after a store write, and the fake
	// forge's): a test swaps the record there.
	at func(op string)

	changedEvents []domain.DependencyUpdatesChanged
	changedStates []domain.DepsState // the stored state when each deps.changed was published
}

func (r *openRig) op(s string) { r.mu.Lock(); r.ops = append(r.ops, s); r.mu.Unlock() }

// step calls the at hook of r; the caller holds mu.
func (r *openRig) step(op string) {
	if r.at != nil {
		r.at(op)
	}
}

func newOpenRig(t *testing.T, eco domain.DepsEcosystem, applyInServer bool) *openRig {
	t.Helper()
	return newOpenRigWith(t, func(r *openRig) []ports.DepsEcosystem {
		r.eco.EXPECT().Name().Return(eco).Maybe()
		r.eco.EXPECT().ApplyInServer().Return(applyInServer).Maybe()
		return []ports.DepsEcosystem{r.eco}
	})
}

// newOpenRigWith is newOpenRig with the ecosystems chosen by the test.
func newOpenRigWith(t *testing.T, ecos func(*openRig) []ports.DepsEcosystem) *openRig {
	t.Helper()
	r := &openRig{
		t: t, repo: name(t, "proj"),
		store: mocks.NewDepsStore(t), meta: mocks.NewRepoMetaStore(t), reader: mocks.NewRepoReader(t),
		repos: mocks.NewGitRepos(t), git: mocks.NewMergeGit(t), signer: mocks.NewCommitSigner(t),
		tips: mocks.NewCIRefTipStore(t), ci: mocks.NewWorkflowTrigger(t), mrs: mocks.NewMergeRequestService(t),
		mrst: mocks.NewMergeRequestStore(t), runs: mocks.NewDepsRunner(t), eco: mocks.NewDepsEcosystem(t), bus: mocks.NewEventBus(t),
		events: make(chan domain.Event, 4),
	}
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String())}
	metaByID(r.meta, r.repo)
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(time.Date(2026, 10, 24, 8, 0, 0, 0, time.UTC)).Maybe()
	r.bus.EXPECT().Publish(mock.Anything, mock.MatchedBy(isDepsChanged)).Run(func(_ context.Context, ev domain.Event) {
		r.mu.Lock()
		r.changedEvents = append(r.changedEvents, ev.(domain.DependencyUpdatesChanged))
		r.changedStates = append(r.changedStates, r.rec.Base().State)
		r.mu.Unlock()
	}).Maybe()
	r.bus.EXPECT().Subscribe(mock.Anything).Return((<-chan domain.Event)(r.events)).Maybe()
	r.store.EXPECT().List(mock.Anything).RunAndReturn(func(context.Context) ([]domain.RepoDeps, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if !slices.ContainsFunc(r.rec.Batches, domain.DepBatch.Queued) {
			return nil, nil
		}
		return []domain.RepoDeps{cloneDeps(r.rec)}, nil
	}).Maybe() // only the queue sees the record: Start settles nothing
	r.store.EXPECT().Get(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, id domain.RepoID) (domain.RepoDeps, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if id != r.rec.RepoID { // the store reads the scope of id
			return domain.RepoDeps{}, domain.ErrNotFound
		}
		got := cloneDeps(r.rec)
		r.step("Get")
		return got, nil
	}).Maybe()
	r.store.EXPECT().MutateForRepo(mock.Anything, r.repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoName, id domain.RepoID, fn func(*domain.RepoDeps) (bool, error)) (domain.RepoDeps, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if id != r.rec.RepoID { // the store pins the write to id
				return domain.RepoDeps{}, domain.ErrNotFound
			}
			cp := cloneDeps(r.rec)
			if _, err := fn(&cp); err != nil {
				return domain.RepoDeps{}, err
			}
			r.rec = cp
			r.step("Mutated")
			return cloneDeps(cp), nil
		}).Maybe()
	r.store.EXPECT().IgnoreForRepo(mock.Anything, r.repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoName, id domain.RepoID, refs []domain.DepRef) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if id != r.rec.RepoID { // the store pins the write to id
				return domain.ErrNotFound
			}
			r.ignored = append(r.ignored, refs...)
			return nil
		}).Maybe()
	r.runners = []domain.CIRunner{{Labels: []string{"ubuntu-latest"}, Kinds: []string{"deps", "deps.npm", "deps.gomod-path-majors"}}}
	r.lister = mocks.NewRunnerLister(t)
	r.lister.EXPECT().ListRunners(mock.Anything).RunAndReturn(func(context.Context) ([]domain.CIRunner, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.step("ListRunners")
		return r.runners, nil
	}).Maybe()
	ecoList := ecos(r)
	b, err := usecase.NewBernard(usecase.BernardConfig{
		Store: r.store, Meta: r.meta, Reader: r.reader, Ecosystems: ecoList,
		Registry: func() ports.DepsRegistry {
			r.registers.Add(1)
			if r.registry != nil {
				return r.registry
			}
			return mocks.NewDepsRegistry(t)
		},
		Bus: r.bus, Clock: clock, CheckAt: "0 6 * * *", Tick: time.Hour,
		Repos: r.repos, Git: r.git, Signer: r.signer, Committer: domain.Identity{Name: "ermite", Email: "ermite@forge.test"},
		Tips: r.tips, CI: r.ci, MRs: r.mrs, MRStore: r.mrst,
		Runs: r.runs, Runners: r.lister, RunnerLabel: "ubuntu-latest", JobTimeout: 10 * time.Minute,
	})
	require.NoError(t, err)
	r.b = b
	return r
}

func actionUpdate() domain.DepUpdate {
	return domain.DepUpdate{
		DepRef:  domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: botWorkflow, Name: "actions/checkout", Version: "v4"},
		Current: "v3", Kind: domain.DepMajor,
	}
}

// happy sets the git side of a successful Open. oldBranch is the current head
// of bernard/deps, the zero id when it does not exist.
func (r *openRig) happy(oldBranch domain.ObjectID) {
	tp, err := domain.ParseTreePath(botWorkflow)
	require.NoError(r.t, err)
	r.happyGit(oldBranch, map[domain.TreePath][]byte{tp: []byte("new")})
	r.reader.EXPECT().OpenBlob(mock.Anything, testRepoID(r.repo.String()), domain.RevisionOf(oid("a")), tp).Return(domain.BlobInfo{Size: 3}, io.NopCloser(strings.NewReader("old")), nil)
	r.eco.EXPECT().Apply(mock.Anything, mock.Anything).Return(map[domain.TreePath][]byte{tp: []byte("new")}, nil)
	r.eco.EXPECT().Validate(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
}

// happyGit sets the git side of the publication of changes on the tip "a".
func (r *openRig) happyGit(oldBranch domain.ObjectID, changes map[domain.TreePath][]byte) {
	t := r.t
	tip, tree, head := oid("a"), oid("b"), oid("c")
	r.branchOld, r.branchNew = oldBranch, head
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("main", true, nil)
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "main").Return(tip, nil)
	if oldBranch.IsZero() {
		r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "bernard/deps").Return(domain.ObjectID{}, domain.ErrNotFound)
	} else {
		r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "bernard/deps").Return(oldBranch, nil)
	}
	r.git.EXPECT().WriteTree(mock.Anything, testRepoID(r.repo.String()), tip, changes).Return(tree, nil)
	r.signer.EXPECT().Sign(mock.Anything).RunAndReturn(func(p []byte) (string, error) {
		assert.Contains(t, string(p), "tree "+tree.String()+"\nparent "+tip.String()+"\nauthor Bernard <bernard@forge.test> ")
		assert.Contains(t, string(p), "committer ermite <ermite@forge.test> ")
		r.op("sign")
		return "-----BEGIN SSH SIGNATURE-----\nAAAA\n-----END SSH SIGNATURE-----\n", nil
	})
	r.git.EXPECT().WriteCommit(mock.Anything, testRepoID(r.repo.String()), mock.Anything).RunAndReturn(func(_ context.Context, _ domain.RepoID, obj []byte) (domain.ObjectID, error) {
		r.commit = bytes.Clone(obj)
		r.op("commit")
		return head, nil
	})
	r.tips.EXPECT().WriteRefTips(mock.Anything, r.repo, mock.Anything, mock.Anything, []string(nil)).RunAndReturn(
		func(_ context.Context, _ domain.RepoName, _ domain.RepoID, tps []domain.CIRefTip, _ []string) error {
			require.Len(r.t, tps, 1)
			r.tip = tps[0]
			r.op("tip")
			return nil
		})
	r.git.EXPECT().UpdateBranch(mock.Anything, testRepoID(r.repo.String()), "bernard/deps", oldBranch, head).RunAndReturn(func(context.Context, domain.RepoID, string, domain.ObjectID, domain.ObjectID) error {
		r.op("branch")
		return nil
	})
	r.ci.EXPECT().OnPush(mock.Anything, r.repo, mock.Anything, mock.Anything, mock.Anything).Run(func(_ context.Context, _ domain.RepoName, _ domain.RepoID, ups []domain.RefUpdate, p domain.Principal) {
		r.pushed, r.pusher = ups, p
		r.op("ci")
	})
}

func (r *openRig) expectCreate(number int64) {
	r.mrst.EXPECT().OpenBySource(mock.Anything, r.rec.RepoID, []string{"bernard/deps"}, mock.Anything).Return(nil, false, nil).Maybe()
	r.mrs.EXPECT().Create(mock.Anything, mock.Anything, r.repo, mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, _ domain.RepoName, params ports.CreateMergeRequestParams) (domain.MergeRequest, error) {
			r.creator, r.created = p, params
			r.op("mr")
			return domain.MergeRequest{Repo: r.repo, Number: number}, nil
		})
}

func TestBernardOpenActions(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Base().Updates = []domain.DepUpdate{up}
	r.happy(domain.ObjectID{})
	r.expectCreate(9)

	got, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.NoError(t, err)

	assert.Equal(t, []string{"sign", "commit", "tip", "branch", "ci", "mr"}, r.ops, "the tip is recorded before the branch moves")
	assert.EqualValues(t, 9, got.Base().MR)
	assert.Equal(t, []domain.DepRef{up.DepRef}, got.Base().MRVersions)
	assert.Equal(t, []domain.DepUpdate{up}, got.Base().MRUpdates, "the snapshot keeps the current versions")
	assert.Equal(t, domain.DepsIdle, got.Base().State)
	assert.Empty(t, got.Base().Error)
	assert.Contains(t, string(r.commit), "gpgsig -----BEGIN SSH SIGNATURE-----")
	assert.Contains(t, string(r.commit), "build(deps): update 1 dependency\n\n- actions/checkout v3 \u2192 v4 ("+botWorkflow+")\n")

	assert.Equal(t, domain.CIRefTip{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Ref: "refs/heads/bernard/deps", Sha: r.branchNew.String(), Actor: "bernard", Pusher: domain.PusherOf(domain.Bot(r.repo)), Trusted: false}, r.tip)
	assert.Equal(t, domain.CIPusherBot, r.tip.Pusher.Kind)
	assert.Equal(t, []domain.RefUpdate{{Old: domain.ZeroOID, New: r.branchNew.String(), Ref: "refs/heads/bernard/deps"}}, r.pushed)
	assert.Equal(t, "bernard", domain.AuthorName(r.pusher))

	assert.Equal(t, "bernard", domain.AuthorName(r.creator))
	assert.Equal(t, "bernard/deps", r.created.Source)
	assert.Equal(t, "main", r.created.Target)
	assert.Equal(t, "build(deps): update 1 dependency", r.created.Title)
	assert.Contains(t, r.created.Description, "- actions/checkout v3 \u2192 v4")
}

func TestBernardOpenUpdateKeepsMR(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4, State: domain.DepsFailed, Error: "boom"}}}
	r.happy(oid("d")) // an earlier Bernard head, with no head recorded
	r.git.EXPECT().ListRange(mock.Anything, testRepoID(r.repo.String()), domain.ObjectID{}, oid("d"), 1).Return([]domain.Commit{{ID: oid("d"), Author: domain.Signature{Name: "Bernard", Email: "bernard@forge.test"}}}, false, nil)
	r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(4)).Return(domain.MergeRequest{Repo: r.repo, Number: 4, State: domain.MRStateOpen}, nil)
	var edited ports.EditMergeRequestParams
	var editor domain.Principal
	r.mrs.EXPECT().Edit(mock.Anything, mock.Anything, r.repo, int64(4), mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, _ domain.RepoName, _ int64, params ports.EditMergeRequestParams) (domain.MergeRequest, error) {
			editor, edited = p, params
			return domain.MergeRequest{}, nil
		})

	got, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.NoError(t, err)
	require.NotNil(t, edited.Title)
	require.NotNil(t, edited.Description)
	assert.Equal(t, "build(deps): update 1 dependency", *edited.Title)
	assert.Contains(t, *edited.Description, "- actions/checkout v3 \u2192 v4")
	assert.Equal(t, "bernard", domain.AuthorName(editor), "edited as the bot")
	assert.Equal(t, []string{"sign", "commit", "tip", "branch", "ci"}, r.ops, "no new merge request")
	assert.EqualValues(t, 4, got.Base().MR)
	assert.Equal(t, domain.DepsIdle, got.Base().State)
	assert.Empty(t, got.Base().Error)
	assert.Equal(t, oid("d").String(), r.pushed[0].Old)
}

func TestBernardOpenRecreatesClosedMR(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4}}}
	r.happy(domain.ObjectID{})
	r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(4)).Return(domain.MergeRequest{Repo: r.repo, Number: 4, State: domain.MRStateClosed}, nil)
	r.expectCreate(5)
	got, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.NoError(t, err)
	assert.EqualValues(t, 5, got.Base().MR)
}

func TestBernardOpenPreconditions(t *testing.T) {
	up := actionUpdate()
	t.Run("stale expected", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.rec.Base().Updates = []domain.DepUpdate{up}
		r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
		stale := up.DepRef
		stale.Version = "v3.9"
		_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{stale})
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
		assert.Equal(t, domain.DepsIdle, r.rec.Base().State)
	})
	t.Run("applying", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.rec.Base().Updates, r.rec.Base().State = []domain.DepUpdate{up}, domain.DepsApplying
		r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
		_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
		assert.ErrorIs(t, err, domain.ErrPreconditionFailed)
	})
	t.Run("replaced after authorization", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.rec.Base().Updates = []domain.DepUpdate{up}
		r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
		replacement := r.snapshot()
		replacement.RepoID = domain.NewRepoID()
		r.at = func(op string) {
			if op == "Get" {
				r.rec = cloneDeps(replacement)
			}
		}
		_, err := r.b.Open(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
		require.ErrorIs(t, err, domain.ErrNotFound)
		assert.Equal(t, replacement, r.snapshot(), "the replacement is not queued")
		r.mu.Lock()
		defer r.mu.Unlock()
		assert.Empty(t, r.changedEvents)
	})
	t.Run("archived", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: testRepoID(r.repo.String()), Archived: true}, nil)
		_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), nil)
		assert.ErrorIs(t, err, domain.ErrArchived)
	})
}

func TestBernardOpenFailureSetsFailed(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Base().Updates = []domain.DepUpdate{up}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("main", true, nil)
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "main").Return(oid("a"), nil)
	r.reader.EXPECT().OpenBlob(mock.Anything, testRepoID(r.repo.String()), mock.Anything, mock.Anything).Return(domain.BlobInfo{}, nil, errors.New(strings.Repeat("x", 5000)))

	_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.Error(t, err)
	assert.Equal(t, domain.DepsFailed, r.rec.Base().State)
	assert.NotEmpty(t, r.rec.Base().Error)
	assert.LessOrEqual(t, len(r.rec.Base().Error), 2048)
	assert.Len(t, r.rec.Base().Updates, 1)
}

func (r *openRig) startWatch() {
	r.b.Start()
	r.t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		r.b.Close(ctx)
	})
}

// snapshot returns a deep copy: the record's slices must not be shared with
// Bernard's goroutines, whose Mutate callbacks write into them.
func (r *openRig) snapshot() domain.RepoDeps {
	r.mu.Lock()
	defer r.mu.Unlock()
	return cloneDeps(r.rec)
}

// cloneDeps deep-copies a record the way the real store decodes a fresh one.
func cloneDeps(d domain.RepoDeps) domain.RepoDeps {
	d.Batches = slices.Clone(d.Batches)
	for i := range d.Batches {
		b := &d.Batches[i]
		b.Updates, b.RunUpdates, b.MRUpdates = slices.Clone(b.Updates), slices.Clone(b.RunUpdates), slices.Clone(b.MRUpdates)
		b.MRVersions = slices.Clone(b.MRVersions)
	}
	return d
}

func TestBernardClosedMRIgnoresItsVersions(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	other := domain.DepUpdate{DepRef: domain.DepRef{Ecosystem: domain.EcosystemActions, Directory: botWorkflow, Name: "x/y", Version: "v2"}, Current: "v1"}
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up, other}, MR: 4, MRVersions: []domain.DepRef{up.DepRef}, MRUpdates: []domain.DepUpdate{up}}}}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.startWatch()

	// Another merge request is none of Bernard's business.
	r.events <- domain.MergeRequestClosed{RepoID: r.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: r.repo, Number: 5}}
	r.events <- domain.MergeRequestClosed{RepoID: r.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: r.repo, Number: 4}}
	require.Eventually(t, func() bool { return r.snapshot().Batches[0].MR == 0 }, 5*time.Second, 5*time.Millisecond)

	got := r.snapshot()
	assert.Empty(t, got.Base().MRVersions)
	assert.Empty(t, got.Base().MRUpdates)
	assert.Equal(t, []domain.DepUpdate{other}, got.Base().Updates)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, []domain.DepRef{up.DepRef}, r.ignored)
	assert.Zero(t, r.registers.Load(), "no check after a close")
}

// A close whose repository is replaced after the event was checked ignores
// nothing: the ignore is pinned to the repository of the event.
func TestBernardClosedMRDoesNotIgnoreOnAReplacement(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Batches = []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4, MRVersions: []domain.DepRef{up.DepRef}, MRUpdates: []domain.DepUpdate{up}}}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil).Once()
	id := r.rec.RepoID
	r.store.ExpectedCalls = slices.DeleteFunc(r.store.ExpectedCalls, func(c *mock.Call) bool { return c.Method == "IgnoreForRepo" })
	r.store.EXPECT().IgnoreForRepo(mock.Anything, r.repo, id, []domain.DepRef{up.DepRef}).RunAndReturn(
		func(context.Context, domain.RepoName, domain.RepoID, []domain.DepRef) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.rec.RepoID = domain.NewRepoID() // replaced between the read and the ignore
			return domain.ErrNotFound
		}).Once()
	r.b.MREventForTest(domain.MergeRequest{Repo: r.repo, Number: 4}, false, id)
	snap := r.snapshot()
	assert.EqualValues(t, 4, snap.Base().MR, "the replacement's record is not cleared")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.ignored)
}

func TestBernardMergedMRClearsAndChecks(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4, MRVersions: []domain.DepRef{up.DepRef}, MRUpdates: []domain.DepUpdate{up}}}}
	// The check finds an archived repository and stops there.
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID, Archived: true}, nil)
	r.startWatch()

	r.events <- domain.MergeRequestMerged{RepoID: r.rec.RepoID, MergeRequest: domain.MergeRequest{Repo: r.repo, Number: 4}}
	require.Eventually(t, func() bool { return r.registers.Load() == 1 }, 5*time.Second, 5*time.Millisecond)

	got := r.snapshot()
	assert.Zero(t, got.Base().MR)
	assert.Empty(t, got.Base().MRVersions)
	assert.Empty(t, got.Base().MRUpdates)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.ignored, "a merge ignores nothing")
}

func TestBernardReconcilesOnStartAndOnGap(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec = domain.RepoDeps{Repo: r.repo, RepoID: testRepoID(r.repo.String()), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4, MRVersions: []domain.DepRef{up.DepRef}}}}
	other := name(t, "other")
	r.store.ExpectedCalls = nil
	r.store.EXPECT().List(mock.Anything).RunAndReturn(func(context.Context) ([]domain.RepoDeps, error) {
		return []domain.RepoDeps{r.snapshot(), {Repo: other}}, nil
	})
	r.store.EXPECT().Get(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, domain.RepoID) (domain.RepoDeps, error) { return r.snapshot(), nil }).Maybe()
	r.store.EXPECT().MutateForRepo(mock.Anything, r.repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoName, id domain.RepoID, fn func(*domain.RepoDeps) (bool, error)) (domain.RepoDeps, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if id != r.rec.RepoID { // the store pins the write to id
				return domain.RepoDeps{}, domain.ErrNotFound
			}
			cp := cloneDeps(r.rec)
			if _, err := fn(&cp); err != nil {
				return domain.RepoDeps{}, err
			}
			r.rec = cp
			return cloneDeps(cp), nil
		}).Maybe()
	r.store.EXPECT().IgnoreForRepo(mock.Anything, r.repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.RepoName, id domain.RepoID, refs []domain.DepRef) error {
			r.mu.Lock()
			defer r.mu.Unlock()
			if id != r.rec.RepoID { // the store pins the write to id
				return domain.ErrNotFound
			}
			r.ignored = append(r.ignored, refs...)
			return nil
		}).Maybe()
	states := make(chan domain.MRState, 4)
	r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(4)).RunAndReturn(func(context.Context, domain.RepoID, int64) (domain.MergeRequest, error) {
		select {
		case s := <-states:
			return domain.MergeRequest{Repo: r.repo, Number: 4, State: s}, nil
		default:
			return domain.MergeRequest{Repo: r.repo, Number: 4, State: domain.MRStateOpen}, nil
		}
	})
	// Closed while Bernard was down: reconciled on Start as a close.
	states <- domain.MRStateClosed
	r.startWatch()
	require.Eventually(t, func() bool { return r.snapshot().Batches[0].MR == 0 }, 5*time.Second, 5*time.Millisecond)
	r.mu.Lock()
	assert.Equal(t, []domain.DepRef{up.DepRef}, r.ignored)
	r.mu.Unlock()

	// Still open after a gap: nothing happens.
	r.mu.Lock()
	r.rec.Base().MR, r.rec.Base().MRVersions = 4, []domain.DepRef{up.DepRef}
	r.mu.Unlock()
	r.events <- domain.EventGap{}
	// Merged unseen: a gap reconciles it as a merge (a check follows).
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: testRepoID(r.repo.String()), Archived: true}, nil)
	states <- domain.MRStateMerged
	r.events <- domain.EventGap{}
	require.Eventually(t, func() bool { return r.registers.Load() == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Zero(t, r.snapshot().Batches[0].MR)
}

func TestBernardOpenAdoptsAnOpenDepsMR(t *testing.T) {
	up := actionUpdate()
	open := domain.MergeRequest{Repo: name(t, "proj"), Number: 8, State: domain.MRStateOpen, Source: "bernard/deps", Target: "main"}
	t.Run("before creating", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.rec.Base().Updates = []domain.DepUpdate{up}
		r.happy(domain.ObjectID{})
		r.mrst.EXPECT().OpenBySource(mock.Anything, r.rec.RepoID, []string{"bernard/deps"}, mock.Anything).Return([]int64{8}, false, nil)
		r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(8)).Return(open, nil)
		r.mrs.EXPECT().Edit(mock.Anything, mock.Anything, r.repo, int64(8), mock.Anything).Return(open, nil) // the adopted request is refreshed
		got, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
		require.NoError(t, err)
		assert.EqualValues(t, 8, got.Base().MR) // Create is not expected: the mock fails on a call
	})
	t.Run("after already exists", func(t *testing.T) {
		r := newOpenRig(t, domain.EcosystemActions, true)
		r.rec.Base().Updates = []domain.DepUpdate{up}
		r.happy(domain.ObjectID{})
		calls := 0
		r.mrst.EXPECT().OpenBySource(mock.Anything, r.rec.RepoID, []string{"bernard/deps"}, mock.Anything).RunAndReturn(
			func(context.Context, domain.RepoID, []string, int) ([]int64, bool, error) {
				calls++
				if calls == 1 {
					return nil, false, nil
				}
				return []int64{8}, false, nil
			})
		r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(8)).Return(open, nil)
		r.mrs.EXPECT().Create(mock.Anything, mock.Anything, r.repo, mock.Anything).Return(domain.MergeRequest{}, domain.ErrAlreadyExists)
		got, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
		require.NoError(t, err)
		assert.EqualValues(t, 8, got.Base().MR)
	})
}

func TestBernardOpenPublishesTheChangeAfterTheFinalMutation(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Base().Updates = []domain.DepUpdate{up}
	r.happy(domain.ObjectID{})
	r.expectCreate(9)
	_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.NoError(t, err)
	r.mu.Lock()
	defer r.mu.Unlock()
	require.Len(t, r.changedEvents, 2)
	assert.Equal(t, r.repo, r.changedEvents[1].Repo)
	assert.Equal(t, []domain.DepsState{domain.DepsQueued, domain.DepsIdle}, r.changedStates, "published once queued, then once the record is Idle")
}

func TestBernardOpenFailurePublishesTheChange(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Base().Updates = []domain.DepUpdate{up}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("", false, nil)
	_, err := r.b.OpenNow(context.Background(), domain.Owner(), r.repo, domain.DepBatchKey(""), []domain.DepRef{up.DepRef})
	require.Error(t, err)
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Equal(t, []domain.DepsState{domain.DepsQueued, domain.DepsFailed}, r.changedStates)
}

func TestBernardDoesNotPublishToAReplacementRepository(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	r.rec.Base().Updates = []domain.DepUpdate{up}
	tp, err := domain.ParseTreePath(botWorkflow)
	require.NoError(t, err)
	changes := map[domain.TreePath][]byte{tp: []byte("new")}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("main", true, nil)
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "main").Return(oid("a"), nil)
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "bernard/deps").Return(domain.ObjectID{}, domain.ErrNotFound)
	r.reader.EXPECT().OpenBlob(mock.Anything, testRepoID(r.repo.String()), domain.RevisionOf(oid("a")), tp).Return(domain.BlobInfo{Size: 3}, io.NopCloser(strings.NewReader("old")), nil)
	r.eco.EXPECT().Apply(mock.Anything, mock.Anything).Return(changes, nil)
	r.eco.EXPECT().Validate(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
	r.git.EXPECT().WriteTree(mock.Anything, testRepoID(r.repo.String()), oid("a"), changes).Return(oid("b"), nil)
	r.signer.EXPECT().Sign(mock.Anything).Return("signed", nil)
	replacement := domain.RepoDeps{Repo: r.repo, RepoID: domain.NewRepoID(), Batches: []domain.DepBatch{{Updates: []domain.DepUpdate{up}}}}
	r.git.EXPECT().WriteCommit(mock.Anything, testRepoID(r.repo.String()), mock.Anything).RunAndReturn(func(context.Context, domain.RepoID, []byte) (domain.ObjectID, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.rec = cloneDeps(replacement)
		return oid("c"), nil
	}).Once()
	_, err = r.b.OpenNow(t.Context(), domain.Owner(), r.repo, "", []domain.DepRef{up.DepRef})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, replacement, r.snapshot())
	r.tips.AssertNotCalled(t, "WriteRefTips", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	r.git.AssertNotCalled(t, "UpdateBranch", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestBernardExistingMRPreparationRejectsReplacement(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	batch := r.rec.Base()
	batch.Updates, batch.MR, batch.Head = []domain.DepUpdate{up}, 4, oid("d")
	tp, err := domain.ParseTreePath(botWorkflow)
	require.NoError(t, err)
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil)
	r.repos.EXPECT().DefaultBranch(mock.Anything, testRepoID(r.repo.String())).Return("main", true, nil)
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "main").Return(oid("a"), nil)
	r.reader.EXPECT().OpenBlob(mock.Anything, testRepoID(r.repo.String()), domain.RevisionOf(oid("a")), tp).Return(domain.BlobInfo{Size: 3}, io.NopCloser(strings.NewReader("old")), nil)
	r.eco.EXPECT().Apply(mock.Anything, mock.Anything).Return(map[domain.TreePath][]byte{tp: []byte("new")}, nil)
	r.eco.EXPECT().Validate(mock.Anything, mock.Anything, mock.Anything).Return(nil, nil)
	replacement := r.snapshot()
	replacement.RepoID = domain.NewRepoID()
	r.git.EXPECT().BranchHead(mock.Anything, testRepoID(r.repo.String()), "bernard/deps").RunAndReturn(func(context.Context, domain.RepoID, string) (domain.ObjectID, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.rec = cloneDeps(replacement)
		return oid("d"), nil
	}).Once()
	_, err = r.b.OpenNow(t.Context(), domain.Owner(), r.repo, "", []domain.DepRef{up.DepRef})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, replacement, r.snapshot())
	r.mrs.AssertNumberOfCalls(t, "MarkReady", 0)
	r.mrs.AssertNumberOfCalls(t, "Edit", 0)
	r.mrs.AssertNumberOfCalls(t, "Create", 0)
}

// A push event delayed past the deletion of its repository does not adopt the
// branch of the repository created under the same name since.
func TestBernardStalePushDoesNotAdoptAReplacement(t *testing.T) {
	for _, c := range []struct {
		name    string
		stale   bool // the push is to a repository deleted since
		adopted bool
	}{
		{"stale event", true, false},
		{"current event", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newOpenRig(t, domain.EcosystemActions, true)
			batch := r.rec.Base()
			batch.Updates, batch.MR, batch.Head, batch.Branch = []domain.DepUpdate{actionUpdate()}, 4, oid("d"), "bernard/deps"
			r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil).Once()
			r.mrst.EXPECT().Get(mock.Anything, r.rec.RepoID, int64(4)).Return(domain.MergeRequest{Repo: r.repo, Number: 4, State: domain.MRStateClosed}, nil).Maybe()
			before := r.snapshot()
			pushed := r.rec.RepoID
			if c.stale {
				pushed = domain.NewRepoID()
			}
			r.b.PushForTest(domain.PushEvent{
				Repo: r.repo, RepoID: pushed,
				Updates: []domain.RefUpdate{{Ref: "refs/heads/bernard/deps", Old: oid("d").String(), New: oid("5").String()}},
			})
			if !c.adopted {
				assert.Equal(t, before, r.snapshot(), "the replacement is untouched")
				return
			}
			snap := r.snapshot()
			assert.True(t, snap.Base().Adopted)
		})
	}
}

// A merge request event is applied only to the repository it is about: a
// stale event whose number matches a merge request of the repository created
// since under the same name changes nothing, and a record replaced after the
// event was checked is not written.
func TestBernardMREventDoesNotActOnAReplacement(t *testing.T) {
	up := actionUpdate()
	for _, c := range []struct {
		name    string
		merged  bool
		gone    bool   // the repository of the event was deleted
		other   bool   // the event is about another repository than the record's
		swapAt  string // the step at which the record is replaced, "" for none
		applied bool
	}{
		{"stale close", false, true, false, "", false},
		{"stale merge", true, true, false, "", false},
		{"record of another repository", false, false, true, "", false},
		{"replaced before the write", true, false, false, "Get", false},
		{"current close", false, false, false, "", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newOpenRig(t, domain.EcosystemActions, true)
			r.rec.Batches = []domain.DepBatch{{Updates: []domain.DepUpdate{up}, MR: 4, MRVersions: []domain.DepRef{up.DepRef}, MRUpdates: []domain.DepUpdate{up}, State: domain.DepsApplying, RunID: 9}}
			id := r.rec.RepoID
			if c.gone || c.other {
				id = domain.NewRepoID()
			}
			if c.gone {
				r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{}, domain.ErrNotFound).Once()
			} else {
				r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: id}, nil).Once()
			}
			replacement := r.snapshot()
			replacement.RepoID = domain.NewRepoID()
			if c.swapAt != "" {
				done := false
				r.at = func(op string) {
					if op == c.swapAt && !done {
						done = true
						r.rec = cloneDeps(replacement)
					}
				}
			}
			if c.applied {
				r.runs.EXPECT().CancelDepsRun(mock.Anything, r.rec.RepoID, int64(9)).Return(nil).Once()
			}
			before := r.snapshot()
			r.b.MREventForTest(domain.MergeRequest{Repo: r.repo, Number: 4}, c.merged, id)
			r.mu.Lock()
			ignored := slices.Clone(r.ignored)
			r.mu.Unlock()
			snap := r.snapshot()
			if c.applied {
				assert.Zero(t, snap.Base().MR)
				assert.Equal(t, []domain.DepRef{up.DepRef}, ignored)
				return
			}
			if c.swapAt != "" {
				before = replacement
			}
			assert.Equal(t, before, snap, "the record is untouched")
			assert.Empty(t, ignored, "no version is ignored")
			r.runs.AssertNotCalled(t, "CancelDepsRun", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

// A push event whose repository cannot be read is dropped: it may be about a
// repository deleted since.
func TestBernardPushWithUnreadableRepositoryChangesNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"gone", domain.ErrNotFound},
		{"read error", errors.New("disk")},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newOpenRig(t, domain.EcosystemActions, true)
			batch := r.rec.Base()
			batch.Updates, batch.MR, batch.Head, batch.Branch = []domain.DepUpdate{actionUpdate()}, 4, oid("d"), "bernard/deps"
			r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{}, c.err).Once()
			before := r.snapshot()
			r.b.PushForTest(domain.PushEvent{
				Repo: r.repo, RepoID: r.rec.RepoID,
				Updates: []domain.RefUpdate{{Ref: "refs/heads/bernard/deps", Old: oid("d").String(), New: oid("5").String()}},
			})
			assert.Equal(t, before, r.snapshot())
		})
	}
}

// A queue step whose write the store refuses because the repository was
// replaced under its name (domain.ErrNotFound from MutateForRepo) treats the
// record as moved: the batch is not marked failed on either repository and
// nothing is logged as an error.
func TestBernardQueueStepOnAReplacedRepositoryIsARecordMove(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	up := actionUpdate()
	batch := r.rec.Base()
	batch.Updates, batch.MR, batch.State = []domain.DepUpdate{up}, 4, domain.DepsDrafted // an automatic batch whose MR holds other versions: requeued
	replacement := r.snapshot()
	replacement.RepoID = domain.NewRepoID()
	done := false
	r.at = func(op string) {
		if op == "Get" && !done { // after the step read the record
			done = true
			r.rec = cloneDeps(replacement)
		}
	}
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: r.rec.RepoID}, nil).Once() // the test resolves the ID
	var logs bytes.Buffer
	ctx := zerowrap.WithCtx(t.Context(), zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &logs}))
	err := r.b.QueueStepForTest(ctx, r.repo, "")
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, replacement, r.snapshot(), "the replacement is neither requeued nor failed")
	assert.NotContains(t, logs.String(), `"level":"error"`, "a moved record is not a failure")
	r.mu.Lock()
	defer r.mu.Unlock()
	assert.Empty(t, r.changedEvents)
}

// A batch whose repository was deleted after the queue listed it is no failure:
// the step takes nothing, returns nil and logs no error.
func TestBernardQueueStepOfADeletedRepositoryIsNoFailure(t *testing.T) {
	r := newOpenRig(t, domain.EcosystemActions, true)
	gone := domain.NewRepoID()                                                                         // the store holds no record for it
	r.meta.EXPECT().Get(mock.Anything, r.repo).Return(domain.Repo{Name: r.repo, ID: gone}, nil).Once() // the test resolves the ID
	before := r.snapshot()
	var logs bytes.Buffer
	ctx := zerowrap.WithCtx(t.Context(), zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &logs}))
	require.NoError(t, r.b.QueueStepForTest(ctx, r.repo, ""))
	assert.Equal(t, before, r.snapshot())
	assert.NotContains(t, logs.String(), `"level":"error"`)
}
