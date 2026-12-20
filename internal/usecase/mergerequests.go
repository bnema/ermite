// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// MaxMergeRequestCommits is the most commits GetMergeRequest returns.
const MaxMergeRequestCommits = ports.MaxMergeRequestCommits

// maxWriteRetries bounds the retries of a write that loses a race with another
// write of the same merge request. Each lost race means another writer won, so
// a writer loses at most as many times as there are other writers at once; the
// retry is a read and a write of ermite-kv, cheap enough for a bound this high.
const maxWriteRetries = 32

// MaxCommentsPerMergeRequest is the most comments a merge request holds. Past
// it AddComment fails with domain.ErrResourceExhausted (resource_exhausted in
// the API). Comments are never deleted, so the limit counts the ones ever added.
const MaxCommentsPerMergeRequest = 1000

const mrTokenPrefix = "mp1:"

// MergeRequests are the merge request use cases (ADR 0017): review, comment,
// close and merge a branch. Reading needs the access of reading the
// repository: a repository the principal may not read, a missing one and an
// unknown number all answer domain.ErrNotFound. Writing needs mr:write, and
// merging mr:merge, on the repository (see scopeAccess), and that scope also
// makes a private repository visible for the action (see writable).
type MergeRequests struct {
	issues     ports.IssueStore
	issueLinks ports.IssueLinkStore
	links      ports.IssueLinkTrigger
	meta       ports.RepoMetaStore
	store      ports.MergeRequestStore
	repos      ports.GitRepos
	git        ports.MergeGit
	signer     ports.CommitSigner
	committer  domain.Identity
	bus        ports.EventBus
	clock      ports.Clock
	maint      ports.MaintenanceScheduler
	ci         ports.WorkflowTrigger    // nil: no CI
	checks     ports.CIChecksReader     // nil: no CI, so no check blocks a merge
	pulls      ports.PullRequestTrigger // nil: no pull_request workflows
	tips       ports.CIRefTipStore      // nil: who merges is not recorded
	verifier   ports.CommitVerifier     // nil: commits are not checked (ADR 0030)
	mergeab    MergeabilityHook         // nil: no mergeability
	autoMerge  ports.AutoMergeTrigger
	mirror     ports.MirrorTrigger   // nil: no outbound mirror
	langs      ports.LanguageTrigger // nil: no language count
	journal    ports.JournalRecorder // nil: no activity journal

	mu sync.Mutex
	// locks are the merge locks, one per repository ID: a repository created
	// again under a name never waits for, nor holds, the lock of the old one.
	locks map[domain.RepoID]chan struct{}

	// after tracks the post-merge side effects running off the request path.
	after sync.WaitGroup
	// afterGate, when set by a test, runs first in the post-merge goroutine.
	afterGate func()
}

var (
	_ ports.MergeRequestService = (*MergeRequests)(nil)
	_ ports.PullGate            = (*MergeRequests)(nil)
)

// MergeRequestsConfig holds what the merge request use cases need. Every field
// is required.
type MergeRequestsConfig struct {
	// Issues and IssueLinks optionally enrich merge request details.
	Issues     ports.IssueStore
	IssueLinks ports.IssueLinkStore
	Links      ports.IssueLinkTrigger // Optional derived issue links.
	Meta       ports.RepoMetaStore
	Store      ports.MergeRequestStore
	// Repos gives the default branch of a repository.
	Repos ports.GitRepos
	Git   ports.MergeGit
	// Signer signs the squash commits.
	Signer ports.CommitSigner
	// Committer is recorded as the committer of the squash commits.
	Committer domain.Identity
	Bus       ports.EventBus
	Clock     ports.Clock
	// Maint queues the maintenance that follows a merge, as it does a push.
	Maint ports.MaintenanceScheduler
	// CI starts the workflows a merge triggers (GitHub runs "push" workflows
	// on a merge) and Checks gives the checks the merge rule reads. Both are
	// optional: without them there is no CI.
	CI     ports.WorkflowTrigger
	Checks ports.CIChecksReader
	// PullRequests starts the pull_request workflows when a request is opened,
	// closed or merged (the push of its source branch reaches CI instead).
	// Optional.
	PullRequests ports.PullRequestTrigger
	// RefTips records who moves the target branch (and deletes the record of a
	// deleted source branch) before the merge does, as a push does
	// (domain.CIRefTip). Optional.
	RefTips ports.CIRefTipStore
	// Mergeability is queued when a request is opened, closed or merged and
	// read by Get and List. Optional: without it Mergeability stays zero.
	Mergeability MergeabilityHook
	// Journal records the opened, merged and closed requests. Optional. A
	// merge is recorded as such, not as a push to its target.
	Journal ports.JournalRecorder
}

// NewMergeRequests builds the merge request use cases.
func NewMergeRequests(cfg MergeRequestsConfig) *MergeRequests {
	return &MergeRequests{
		issues: cfg.Issues, issueLinks: cfg.IssueLinks, links: cfg.Links, meta: cfg.Meta, store: cfg.Store, repos: cfg.Repos, git: cfg.Git, signer: cfg.Signer,
		committer: cfg.Committer, bus: cfg.Bus, clock: cfg.Clock, maint: cfg.Maint, ci: cfg.CI, checks: cfg.Checks, pulls: cfg.PullRequests, tips: cfg.RefTips, mergeab: cfg.Mergeability,
		journal: cfg.Journal, locks: make(map[domain.RepoID]chan struct{}),
	}
}

// WithLanguages makes a merge queue the language count. Call before the first merge.
func (m *MergeRequests) WithLanguages(t ports.LanguageTrigger) *MergeRequests {
	m.langs = t
	return m
}

// WithMirror makes a merge notify outbound mirrors. Call before the first merge.
func (m *MergeRequests) WithMirror(t ports.MirrorTrigger) *MergeRequests {
	m.mirror = t
	return m
}

// WithVerifier makes GetMergeRequest fill the signature state of the commits
// it lists (ADR 0030).
func (m *MergeRequests) WithVerifier(v ports.CommitVerifier) *MergeRequests {
	m.verifier = v
	return m
}

// Wait waits for the post-merge side effects still running (source branch
// deletion, events, CI and mergeability hooks), or for ctx to end. Call it
// before closing what they use.
func (m *MergeRequests) Wait(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		m.after.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// lockRepo takes the merge lock of the repository of ID id, waiting until ctx ends. The
// merges of one repository, and the creation of its merge requests, run one at
// a time. The returned function releases the lock.
// Lock order is merge lock → store (meta.Mutate / kv). Nothing holding a
// store transaction or a CI lock may take this lock. MergeRequests never
// calls Repos.Update.
func (m *MergeRequests) lockRepo(ctx context.Context, id domain.RepoID) (unlock func(), err error) {
	m.mu.Lock()
	ch, ok := m.locks[id]
	if !ok {
		ch = make(chan struct{}, 1)
		m.locks[id] = ch
	}
	m.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// readable looks the repository up and applies the read rule: reading merge
// requests needs the access of reading the repository (canRead). repo:write
// alone does not read them, as it does not fetch a private repository either.
func (m *MergeRequests) readable(ctx context.Context, p domain.Principal, name domain.RepoName) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, m.meta, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if !canRead(p, repo) {
		return domain.Repo{}, domain.ErrNotFound
	}
	return repo, nil
}

// writable looks the repository up for an action that needs a merge request
// scope. A principal whose token holds that scope on the repository sees the
// repository for this action even without repo:read, so that the agent preset
// (repo:write, mr:write) can open a request on the private repository it just
// pushed. A principal with neither repo:read nor the scope, and an unknown
// repository, still get domain.ErrNotFound; one that can read the repository
// but lacks the scope gets the error of scopeAccess.
func (m *MergeRequests) writable(ctx context.Context, p domain.Principal, name domain.RepoName, scope domain.Scope) (domain.Repo, error) {
	repo, err := m.writeAccess(ctx, p, name, scope)
	if err != nil {
		return domain.Repo{}, err
	}
	if repo.Archived {
		return domain.Repo{}, domain.ErrArchived
	}
	return repo, nil
}

// writeAccess authorizes writes, including closing existing requests on archived repositories.
func (m *MergeRequests) writeAccess(ctx context.Context, p domain.Principal, name domain.RepoName, scope domain.Scope) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, m.meta, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if !canRead(p, repo) && !p.Allows(scope, name, repo.ID) {
		return domain.Repo{}, domain.ErrNotFound
	}
	if err := scopeAccess(p, repo, scope); err != nil {
		return domain.Repo{}, err
	}
	return repo, nil
}

// withHead fills HeadID of an open request from its source branch: zero when
// the branch is gone. Merged and closed requests keep the head they stored.
func (m *MergeRequests) withHead(ctx context.Context, id domain.RepoID, mr domain.MergeRequest) (domain.MergeRequest, error) {
	if !mr.IsOpen() {
		return mr, nil
	}
	head, err := m.git.BranchHead(ctx, id, mr.Source)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		mr.HeadID = domain.ObjectID{}
	case err != nil:
		return domain.MergeRequest{}, err
	default:
		mr.HeadID = head
	}
	return mr, nil
}

// branchOrZero returns the head of a branch, the zero id when it is gone.
func (m *MergeRequests) branchOrZero(ctx context.Context, repo domain.RepoID, branch string) (domain.ObjectID, error) {
	head, err := m.git.BranchHead(ctx, repo, branch)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ObjectID{}, nil
	}
	return head, err
}

// Create opens a merge request and publishes MergeRequestOpened. The principal
// needs mr:write. A request that breaks a rule of ADR 0017 (the texts, a
// branch that does not exist, source and target the same) is rejected whole
// with an *domain.InvalidFieldsError naming the fields. An open request with
// the same source and target gives domain.ErrAlreadyExists.
func (m *MergeRequests) Create(ctx context.Context, p domain.Principal, name domain.RepoName, params ports.CreateMergeRequestParams) (domain.MergeRequest, error) {
	repo, err := m.writable(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	var v domain.Violations
	title, err := domain.ParseMRTitle(params.Title)
	if err != nil {
		v.AddErr("title", err)
	}
	desc, err := domain.ParsePlainText(params.Description)
	if err != nil {
		v.AddErr("description", err)
	}
	// Under the lock, so that two requests for the same pair cannot both pass
	// the check for an existing one, and a merge that deletes its source
	// cannot remove a branch between its check here and the creation.
	unlock, err := m.lockRepo(ctx, repo.ID)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	defer unlock()
	source, target, err := m.checkBranches(ctx, name, repo.ID, params, &v)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	if err := v.Err(); err != nil {
		return domain.MergeRequest{}, err
	}
	existing, err := m.store.List(ctx, repo.ID)
	if err != nil {
		return domain.MergeRequest{}, fmt.Errorf("list merge requests of %q: %w", name, err)
	}
	for _, e := range existing {
		if e.IsOpen() && e.Source == source && e.Target == target {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d already merges %s into %s", domain.ErrAlreadyExists, e.Number, source, target)
		}
	}

	now := m.clock.Now().UTC()
	mr, err := m.store.Create(ctx, repo.ID, domain.MergeRequest{
		Repo: name, Title: title, Description: desc, Source: source, Target: target,
		State: domain.MRStateOpen, Author: domain.AuthorName(p), CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return domain.MergeRequest{}, fmt.Errorf("create merge request of %q: %w", name, err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Str("repo", name.String()).Int64("number", mr.Number).
		Str("source", source).Str("target", target).
		Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("merge request opened")
	mr, err = m.withHead(ctx, repo.ID, mr)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	recordActivity(ctx, m.meta, repo, now)
	record(ctx, m.journal, journalMR(domain.JournalMergeRequestOpened, domain.AuthorName(p), repo.ID, mr, now))
	m.bus.Publish(ctx, domain.MergeRequestOpened{MergeRequest: mr, At: now, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	if m.links != nil {
		m.links.OnMergeRequestChanged(ctx, p, repo, mr.Number)
	}
	if m.mergeab != nil {
		m.mergeab.OnOpened(ctx, repo.ID, mr)
	}
	if m.pulls != nil {
		// The commits the opening is for are the ones of now.
		base, _ := m.branchOrZero(ctx, repo.ID, target)
		m.pulls.OnPullRequest(ctx, name, repo.ID, ports.PullRequestEvent{Number: mr.Number, Action: domain.PullOpened, Target: mr.Target, Head: mr.HeadID, Base: base}, p)
	}
	return mr, nil
}

// checkBranches validates the branches of a new request and returns them, with
// the default branch filled in for the target.
//
// Only a branch that does not exist is a violation. Any other failure to read
// Git is returned as an error, so that it is logged and masked, not shown in
// the field violations.
func (m *MergeRequests) checkBranches(ctx context.Context, name domain.RepoName, id domain.RepoID, params ports.CreateMergeRequestParams, v *domain.Violations) (source, target string, err error) {
	source, target = params.Source, params.Target
	if source == "" {
		v.Add("source_branch", "is required")
	} else if _, err := domain.ParseBranchName(source); err != nil {
		v.Add("source_branch", "is not a valid branch name")
		source = ""
	}
	if target == "" {
		def, exists, err := m.repos.DefaultBranch(ctx, id)
		switch {
		case err != nil: // includes domain.ErrNotFound: the repository is gone
			return "", "", fmt.Errorf("read the default branch of %q: %w", name, err)
		case !exists:
			v.Add("target_branch", fmt.Sprintf("is empty and the default branch %q does not exist", def))
		default:
			target = def
		}
	} else if _, err := domain.ParseBranchName(target); err != nil {
		v.Add("target_branch", "is not a valid branch name")
		target = ""
	}
	if source != "" && source == target {
		v.Add("target_branch", "must differ from source_branch")
		return source, target, nil
	}
	for _, b := range []struct{ field, name string }{{"source_branch", source}, {"target_branch", target}} {
		if b.name == "" {
			continue
		}
		_, err := m.git.BranchHead(ctx, id, b.name)
		if errors.Is(err, domain.ErrNotFound) {
			v.Add(b.field, fmt.Sprintf("branch %q does not exist", b.name))
		} else if err != nil {
			return "", "", fmt.Errorf("read branch %q of %q: %w", b.name, name, err)
		}
	}
	return source, target, nil
}

// List returns a page of the merge requests of a repository, highest number
// first. The open ones carry the head of their source branch. The page token
// names the last number of the previous page, so requests created between two
// pages never shift the others.
func (m *MergeRequests) List(ctx context.Context, p domain.Principal, name domain.RepoName, params ports.ListMergeRequestsParams) (ports.MergeRequestPage, error) {
	size, err := pageSize(params.PageSize)
	if err != nil {
		return ports.MergeRequestPage{}, err
	}
	after, err := decodeMRToken(params.PageToken)
	if err != nil {
		return ports.MergeRequestPage{}, err
	}
	repo, err := m.readable(ctx, p, name)
	if err != nil {
		return ports.MergeRequestPage{}, err
	}
	all, err := m.store.List(ctx, repo.ID)
	if err != nil {
		return ports.MergeRequestPage{}, fmt.Errorf("list merge requests of %q: %w", name, err)
	}
	var page ports.MergeRequestPage
	page.MergeRequests, page.NextPageToken = pageAfter(all, size,
		func(mr domain.MergeRequest) bool {
			return (params.State == "" || mr.State == params.State) && (after == 0 || mr.Number < after)
		},
		encodeMRToken)
	tips := map[string]domain.ObjectID{} // one BranchHead per distinct target
	for i, mr := range page.MergeRequests {
		if page.MergeRequests[i], err = m.withHead(ctx, repo.ID, mr); err != nil {
			return ports.MergeRequestPage{}, err
		}
		if m.mergeab == nil || !mr.IsOpen() {
			continue
		}
		tip, ok := tips[mr.Target]
		if !ok {
			if tip, err = m.branchOrZero(ctx, repo.ID, mr.Target); err != nil {
				return ports.MergeRequestPage{}, err
			}
			tips[mr.Target] = tip
		}
		if page.Mergeability == nil {
			page.Mergeability = map[int64]domain.Mergeability{}
		}
		page.Mergeability[mr.Number] = m.mergeab.Read(ctx, repo.ID, page.MergeRequests[i], tip)
	}
	return page, nil
}

// MarkReady implements ports.MergeRequestService: the title of an open draft
// loses its draft prefix, so the request can be merged. The principal needs
// mr:write. A request that is not open, or not a draft, gives
// domain.ErrPreconditionFailed.
func (m *MergeRequests) MarkReady(ctx context.Context, p domain.Principal, name domain.RepoName, number int64) (domain.MergeRequest, error) {
	repo, err := m.writable(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	unlock, err := m.lockRepo(ctx, repo.ID) // a merge sees the request as it is after
	if err != nil {
		return domain.MergeRequest{}, err
	}
	defer unlock()
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repo.ID, number)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		if !mr.IsOpen() {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
		}
		title, ok := domain.ReadyTitle(mr.Title)
		if !ok {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d is not a draft", domain.ErrPreconditionFailed, number)
		}
		mr.Title, mr.UpdatedAt = title, m.clock.Now().UTC()
		err = m.store.Update(ctx, repo.ID, mr)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.MergeRequest{}, fmt.Errorf("mark !%d of %q ready: %w", number, name, err)
		}
		recordActivity(ctx, m.meta, repo, mr.UpdatedAt)
		m.bus.Publish(ctx, domain.MergeRequestReady{MergeRequest: mr, At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		if m.links != nil {
			m.links.OnMergeRequestChanged(ctx, p, repo, number)
		}
		return m.withHead(ctx, repo.ID, mr)
	}
	return domain.MergeRequest{}, fmt.Errorf("mark !%d of %q ready: %w", number, name, domain.ErrConflict)
}

// CountOpen implements ports.MergeRequestService.
func (m *MergeRequests) CountOpen(ctx context.Context, p domain.Principal, name domain.RepoName) (int, error) {
	repo, err := m.readable(ctx, p, name)
	if err != nil {
		return 0, err
	}
	n, err := m.store.CountOpen(ctx, repo.ID)
	if err != nil {
		return 0, fmt.Errorf("count open merge requests of %q: %w", name, err)
	}
	return n, nil
}

// Mergeability implements ports.MergeRequestService: the mergeability of an
// open merge request for the current tips, queued when there is no up-to-date
// result. It is the zero value for a request that is not open, or without a
// mergeability service.
func (m *MergeRequests) Mergeability(ctx context.Context, p domain.Principal, name domain.RepoName, number int64) (domain.Mergeability, error) {
	repo, mr, err := m.get(ctx, p, name, number)
	if err != nil {
		return domain.Mergeability{}, err
	}
	if m.mergeab == nil || !mr.IsOpen() {
		return domain.Mergeability{}, nil
	}
	if mr, err = m.withHead(ctx, repo.ID, mr); err != nil {
		return domain.Mergeability{}, err
	}
	tip, err := m.branchOrZero(ctx, repo.ID, mr.Target)
	if err != nil {
		return domain.Mergeability{}, err
	}
	return m.mergeab.Read(ctx, repo.ID, mr, tip), nil
}

func encodeMRToken(last domain.MergeRequest) string {
	return base64.RawURLEncoding.EncodeToString([]byte(mrTokenPrefix + strconv.FormatInt(last.Number, 10)))
}

// decodeMRToken returns 0 for the empty token.
func decodeMRToken(tok string) (int64, error) {
	if tok == "" {
		return 0, nil
	}
	raw, ok := decodeToken(tok, mrTokenPrefix)
	if ok {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, fmt.Errorf("%w: merge requests", domain.ErrInvalidPageToken)
}

// get reads a merge request of a repository the principal can read.
func (m *MergeRequests) get(ctx context.Context, p domain.Principal, name domain.RepoName, number int64) (domain.Repo, domain.MergeRequest, error) {
	repo, err := m.readable(ctx, p, name)
	if err != nil {
		return domain.Repo{}, domain.MergeRequest{}, err
	}
	mr, err := m.store.Get(ctx, repo.ID, number)
	if err != nil {
		return domain.Repo{}, domain.MergeRequest{}, err
	}
	return repo, mr, nil
}

// windowLimits is the diff limits of a read: nil gives
// domain.DefaultDiffLimits (the API contract, generated files read); a window
// lists every file (MaxFiles 0), reads From..To and skips generated files; a
// Full window reads the one file From with domain.OneFileDiffLimits. An invalid
// window (negative, To < From, Full without To == From+1) is domain.ErrInvalid.
func windowLimits(w *ports.FileWindow) (domain.DiffLimits, error) {
	if w == nil {
		return domain.DefaultDiffLimits(), nil
	}
	if w.From < 0 || w.To < 0 || (w.To != 0 && w.To < w.From) || (w.Full && w.To != w.From+1) {
		return domain.DiffLimits{}, fmt.Errorf("%w: file window [%d, %d) full=%t", domain.ErrInvalid, w.From, w.To, w.Full)
	}
	if w.Full {
		return domain.OneFileDiffLimits(w.From), nil
	}
	l := domain.DefaultDiffLimits()
	l.MaxFiles, l.From, l.To, l.SkipGenerated = 0, w.From, w.To, true
	return l, nil
}

// Get returns a merge request with its commits, its diff, its comments and the
// read position. The diff compares the merge base of the target and the head
// with the head ("target...head"), within domain.DefaultDiffLimits. With
// opts.SinceLastRead it compares the head recorded by MarkRead with the
// current head instead, which works after a force-push as long as the recorded
// commit still exists; when none was recorded the diff is the default one, and
// when the recorded commit is gone too, with LastReadLost set. A merged or
// closed request keeps the head and the base it had.
//
// opts.Files lists every changed file and reads the hunks of a window of them
// only; opts.Base and opts.Head make Get fail with domain.ErrConflict when the
// diff is no longer the one the caller shows (before any diff is read);
// opts.DiffOnly skips the commits. An invalid window gives domain.ErrInvalid.
func (m *MergeRequests) Get(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, opts ports.GetMergeRequestOptions) (ports.MergeRequestDetail, error) {
	limits, err := windowLimits(opts.Files)
	if err != nil {
		return ports.MergeRequestDetail{}, err
	}
	repo, mr, err := m.get(ctx, p, name, number)
	if err != nil {
		return ports.MergeRequestDetail{}, err
	}
	if mr, err = m.withHead(ctx, repo.ID, mr); err != nil {
		return ports.MergeRequestDetail{}, err
	}
	if !opts.Head.IsZero() && opts.Head != mr.HeadID {
		return ports.MergeRequestDetail{}, fmt.Errorf("%w: the head of !%d moved to %s", domain.ErrConflict, number, mr.HeadID)
	}
	// checkBase fails when the caller shows another diff base than base.
	checkBase := func(base domain.ObjectID) error {
		if !opts.Base.IsZero() && opts.Base != base {
			return fmt.Errorf("%w: the diff base of !%d is now %s", domain.ErrConflict, number, base)
		}
		return nil
	}
	d := ports.MergeRequestDetail{MergeRequest: mr}
	if m.issues != nil && m.issueLinks != nil && repo.Settings.IssuesEnabled() {
		links, err := m.issueLinks.LinksOfMergeRequest(ctx, repo.ID, number)
		if err != nil {
			return ports.MergeRequestDetail{}, err
		}
		links = slices.Clone(links)
		slices.SortFunc(links, func(a, b domain.IssueLink) int {
			if a.Issue < b.Issue {
				return -1
			}
			if a.Issue > b.Issue {
				return 1
			}
			return 0
		})
		if len(links) > MaxIssueLinksPerIssue {
			links = links[:MaxIssueLinksPerIssue]
		}
		for _, link := range links {
			issue, err := m.issues.Get(ctx, repo.ID, link.Issue)
			if errors.Is(err, domain.ErrNotFound) {
				continue
			}
			if err != nil {
				return ports.MergeRequestDetail{}, err
			}
			d.Issues = append(d.Issues, ports.MergeRequestIssue{Number: issue.Number, Title: issue.Title, State: issue.State, Closes: link.Closes})
		}
		events, err := m.issueLinks.EventsOfMergeRequest(ctx, repo.ID, number)
		if err != nil {
			return ports.MergeRequestDetail{}, err
		}
		for _, event := range events {
			d.IssueEvents = append(d.IssueEvents, ports.IssueEventDetail{Event: event, MergeRequestTitle: mr.Title})
		}
	}
	if m.mergeab != nil && mr.IsOpen() {
		tip, err := m.branchOrZero(ctx, repo.ID, mr.Target)
		if err != nil {
			return ports.MergeRequestDetail{}, err
		}
		d.Mergeability = m.mergeab.Read(ctx, repo.ID, mr, tip)
	}
	if d.Comments, err = m.store.ListComments(ctx, repo.ID, number); err != nil {
		return ports.MergeRequestDetail{}, fmt.Errorf("list comments of !%d in %q: %w", number, name, err)
	}
	d.Verdicts = domain.CurrentVerdicts(d.Comments, mr.HeadID)
	if d.LastReadID, err = m.store.GetRead(ctx, repo.ID, number); err != nil {
		return ports.MergeRequestDetail{}, err
	}
	d.HeadUnread = !mr.HeadID.IsZero() && mr.HeadID != d.LastReadID

	exclude, base, err := m.rangeOf(ctx, repo.ID, mr)
	if err != nil {
		return ports.MergeRequestDetail{}, err
	}
	head := mr.HeadID
	if head.IsZero() {
		return d, checkBase(domain.ObjectID{}) // the source branch is gone: no commits, no diff
	}
	if !mr.IsOpen() {
		// After a squash the reviewed commits are only reachable from the
		// source branch; once it is deleted, gc may prune them.
		switch ok, err := m.git.HasCommit(ctx, repo.ID, head); {
		case err != nil:
			return ports.MergeRequestDetail{}, err
		case !ok:
			// The reviewed commits are gone: no commits, no diff.
			if err := checkBase(domain.ObjectID{}); err != nil {
				return ports.MergeRequestDetail{}, err
			}
			return d, nil
		}
	}
	if !opts.DiffOnly {
		if d.Commits, d.CommitsTruncated, err = m.git.ListRange(ctx, repo.ID, exclude, head, MaxMergeRequestCommits); err != nil {
			return ports.MergeRequestDetail{}, err
		}
		verifyCommits(ctx, m.verifier, repo.ID, d.Commits)
		if !d.LastReadID.IsZero() {
			for i, c := range d.Commits {
				if c.ID == d.LastReadID {
					d.NewCommits = i
					break
				}
			}
		}
	}
	if opts.SinceLastRead && !d.LastReadID.IsZero() {
		switch ok, err := m.git.HasCommit(ctx, repo.ID, d.LastReadID); {
		case err != nil:
			return ports.MergeRequestDetail{}, err
		case ok:
			base = d.LastReadID
		default:
			d.LastReadLost = true
		}
	}
	if err := checkBase(base); err != nil {
		return ports.MergeRequestDetail{}, err
	}
	if base.IsZero() {
		return d, nil
	}
	d.DiffBaseID = base
	if d.Stats, d.Diff, err = m.git.DiffCommits(ctx, repo.ID, base, head, limits); err != nil {
		return ports.MergeRequestDetail{}, err
	}
	// The page of a client without scripts reads one collapsed file in full.
	if i := opts.Load; i != nil && *i >= 0 && *i < len(d.Diff.Files) && d.Diff.Files[*i].Omitted.Collapsed() {
		_, one, err := m.git.DiffCommits(ctx, repo.ID, base, head, domain.OneFileDiffLimits(*i))
		if err != nil {
			return ports.MergeRequestDetail{}, err
		}
		if *i < len(one.Files) {
			d.Diff.Files[*i] = one.Files[*i]
		}
	}
	return d, nil
}

// rangeOf returns what the review of a request compares: the commit whose
// history the request's commits exclude, and the base of its diff. For an open
// request they are the tip of the target and the merge base of the target and
// the head; both are zero when the target is gone or shares no history with
// the head. A merged or closed request keeps the base it stored for both.
func (m *MergeRequests) rangeOf(ctx context.Context, id domain.RepoID, mr domain.MergeRequest) (exclude, base domain.ObjectID, err error) {
	return mrRange(ctx, m.git, id, mr)
}

func mrRange(ctx context.Context, git ports.MergeGit, id domain.RepoID, mr domain.MergeRequest) (exclude, base domain.ObjectID, err error) {
	if !mr.IsOpen() {
		return mr.BaseID, mr.BaseID, nil
	}
	if mr.HeadID.IsZero() {
		return domain.ObjectID{}, domain.ObjectID{}, nil
	}
	tip, err := git.BranchHead(ctx, id, mr.Target)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.ObjectID{}, domain.ObjectID{}, nil
	}
	if err != nil || tip.IsZero() {
		return domain.ObjectID{}, domain.ObjectID{}, err
	}
	base, err = git.MergeBase(ctx, id, tip, mr.HeadID)
	if errors.Is(err, domain.ErrNotFound) {
		return tip, domain.ObjectID{}, nil
	}
	return tip, base, err
}

// AddComment adds a comment and publishes CommentAdded. The principal needs
// mr:write. The text must follow the rules of ADR 0032 and not be blank unless carrying a verdict; a
// comment on a line must name a line of the current diff of the request (see
// domain.Diff.HasLine), else the call fails with domain.ErrInvalid. A request
// that is not open gives domain.ErrPreconditionFailed, and one that already
// holds MaxCommentsPerMergeRequest comments domain.ErrResourceExhausted.
func (m *MergeRequests) AddComment(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, params ports.AddCommentParams) (domain.Comment, error) {
	repo, err := m.writable(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.Comment{}, err
	}
	mr, err := m.store.Get(ctx, repo.ID, number)
	if err != nil {
		return domain.Comment{}, err
	}
	var v domain.Violations
	text, err := domain.ParsePlainText(params.Text)
	switch {
	case err != nil:
		v.AddErr("text", err)
	case text.IsBlank() && params.Verdict == domain.VerdictNone:
		v.Add("text", "is required")
	}
	general := params.Path == ""
	switch {
	case general && (params.Line != 0 || params.Side != domain.SideNone || params.StartLine != 0):
		v.Add("path", "is required with line and side")
	case !general && params.Line < 1:
		v.Add("line", "must be 1 or more with a path")
	case !general && params.Side != domain.SideOld && params.Side != domain.SideNew:
		v.Add("side", "is required with a path")
	}
	if params.StartLine != 0 && (params.StartLine < 1 || params.StartLine >= params.Line) {
		v.Add("start_line", "must be 1 or more and less than line")
	}
	if params.Verdict > domain.VerdictChangesRequested {
		v.Add("verdict", "is unknown")
	}
	if params.ReplyTo != 0 {
		if params.Path != "" || params.Line != 0 || params.StartLine != 0 || params.Side != domain.SideNone || params.Verdict != domain.VerdictNone {
			v.Add("reply_to", "a reply cannot specify an anchor or verdict")
		}
	}
	if err := v.Err(); err != nil {
		return domain.Comment{}, err
	}
	if params.ReplyTo != 0 {
		root, err := m.replyRoot(ctx, repo.ID, number, params.ReplyTo)
		if err != nil {
			return domain.Comment{}, err
		}
		params.Path, params.Line, params.StartLine, params.Side = root.Path, root.Line, root.StartLine, root.Side
	}
	if params.Verdict != domain.VerdictNone {
		if err := scopeAccess(p, repo, domain.ScopeMRReview); err != nil {
			return domain.Comment{}, err
		}
	}
	if !mr.IsOpen() {
		return domain.Comment{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
	}

	if mr, err = m.withHead(ctx, repo.ID, mr); err != nil {
		return domain.Comment{}, err
	}
	if !general && params.ReplyTo == 0 {
		if err := m.checkLine(ctx, repo.ID, mr, params); err != nil {
			return domain.Comment{}, err
		}
	}

	var c domain.Comment
	for range maxWriteRetries {
		if mr.CommentSeq >= MaxCommentsPerMergeRequest {
			return domain.Comment{}, fmt.Errorf("%w: !%d already has %d comments", domain.ErrResourceExhausted, number, MaxCommentsPerMergeRequest)
		}
		c = domain.Comment{
			ID: mr.CommentSeq + 1, Author: domain.AuthorName(p), Path: params.Path, Line: params.Line, Side: params.Side,
			ReplyTo: params.ReplyTo, StartLine: params.StartLine, Verdict: params.Verdict, Resolved: params.Verdict == domain.VerdictApprove,
			CommitID: mr.HeadID, Text: text, CreatedAt: m.clock.Now().UTC(),
		}
		mr.CommentSeq, mr.UpdatedAt = c.ID, c.CreatedAt
		err = m.store.SaveComment(ctx, repo.ID, mr, c)
		if !errors.Is(err, domain.ErrConflict) {
			break
		}
		// Another write got in between: read the request again.
		fresh, gerr := m.store.Get(ctx, repo.ID, number)
		if gerr != nil {
			return domain.Comment{}, gerr
		}
		if !fresh.IsOpen() {
			return domain.Comment{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, fresh.State)
		}
		if !general && params.ReplyTo == 0 && fresh.Target != mr.Target {
			return domain.Comment{}, fmt.Errorf("%w: the merge request target changed; reload the diff before commenting", domain.ErrConflict)
		}
		if params.ReplyTo != 0 {
			// The root may have been deleted by the write that got in between.
			if _, rerr := m.replyRoot(ctx, repo.ID, number, params.ReplyTo); rerr != nil {
				return domain.Comment{}, rerr
			}
		}
		fresh.HeadID = mr.HeadID
		mr = fresh
	}
	if err != nil {
		return domain.Comment{}, fmt.Errorf("save comment on !%d of %q: %w", number, name, err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Str("repo", name.String()).Int64("number", number).Int64("comment", c.ID).
		Int64("reply_to", c.ReplyTo).Str("verdict", c.Verdict.String()).Bool("on_line", !general).Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("comment added")
	recordActivity(ctx, m.meta, repo, c.CreatedAt)
	m.bus.Publish(ctx, domain.CommentAdded{
		Repo: name, Number: number, Comment: c, At: c.CreatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt,
	})
	if m.links != nil {
		m.links.OnMergeRequestChanged(ctx, p, repo, number)
	}
	return c, nil
}

// checkLine verifies that a comment designates a line of the current diff of
// the request.
func (m *MergeRequests) checkLine(ctx context.Context, id domain.RepoID, mr domain.MergeRequest, params ports.AddCommentParams) error {
	var v domain.Violations
	_, base, err := m.rangeOf(ctx, id, mr)
	if err != nil {
		return err
	}
	if mr.HeadID.IsZero() || base.IsZero() {
		v.Add("path", "the merge request has no diff to comment on")
		return v.Err()
	}
	// A comment may be on a file past the 300th that the web view lists, so
	// the file is looked up among all the files (MaxFiles 0). Reading every
	// file's hunks within the default total limits would reject a comment on a
	// file the earlier ones left no budget for. So a first read lists the files
	// with no hunks (From past the end: cheap, git is stopped at once), and a
	// second loads the one file in full (a Full window: the byte guard and
	// domain.MaxOneFileLines only, generated files included), as the web view
	// does when it loads a collapsed file: any line the page can show can be
	// commented on, and a file over those limits takes no line comment.
	list := domain.DefaultDiffLimits()
	list.MaxFiles, list.From = 0, math.MaxInt
	_, diff, err := m.git.DiffCommits(ctx, id, base, mr.HeadID, list)
	if err != nil {
		return err
	}
	idx := slices.IndexFunc(diff.Files, func(f domain.FileDiff) bool { return f.CommentPath() == params.Path })
	if idx >= 0 {
		one, err := windowLimits(&ports.FileWindow{From: idx, To: idx + 1, Full: true})
		if err != nil {
			return err
		}
		if _, diff, err = m.git.DiffCommits(ctx, id, base, mr.HeadID, one); err != nil {
			return err
		}
	}
	if idx < 0 || !diff.HasLine(params.Path, params.Side, params.Line) {
		v.Add("path", fmt.Sprintf("%s:%d on the %s side is not a line of the diff", params.Path, params.Line, params.Side))
	}
	if params.StartLine != 0 && !diff.HasLine(params.Path, params.Side, params.StartLine) {
		v.Add("start_line", "is not a line of the diff")
	}
	return v.Err()
}

// ResolveComment marks a comment resolved or unresolved. The principal needs
// mr:write. An unknown comment gives domain.ErrNotFound and a request that is
// not open domain.ErrPreconditionFailed. Setting the state the comment already
// has succeeds and writes nothing.
func (m *MergeRequests) ResolveComment(ctx context.Context, p domain.Principal, name domain.RepoName, number, commentID int64, resolved bool) (domain.Comment, error) {
	repo, err := m.writable(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.Comment{}, err
	}
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repo.ID, number)
		if err != nil {
			return domain.Comment{}, err
		}
		c, err := m.store.GetComment(ctx, repo.ID, number, commentID)
		if err != nil {
			return domain.Comment{}, err
		}
		if !mr.IsOpen() {
			return domain.Comment{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
		}
		if c.IsReply() {
			var v domain.Violations
			v.Add("comment_id", fmt.Sprintf("resolve the thread on its root ^%d", c.ReplyTo))
			return domain.Comment{}, v.Err()
		}
		if c.Resolved == resolved {
			return c, nil
		}
		c.Resolved = resolved
		mr.UpdatedAt = m.clock.Now().UTC()
		err = m.store.SaveComment(ctx, repo.ID, mr, c)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.Comment{}, fmt.Errorf("resolve comment %d of !%d in %q: %w", commentID, number, name, err)
		}
		m.bus.Publish(ctx, domain.CommentResolved{Repo: name, Number: number, Comment: c, At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		return c, nil
	}
	return domain.Comment{}, fmt.Errorf("resolve comment %d of !%d in %q: %w", commentID, number, name, domain.ErrConflict)
}

// Close closes an open merge request without merging it and publishes
// MergeRequestClosed. The principal needs mr:write. A request that is not open
// gives domain.ErrPreconditionFailed. The request keeps the head it had and
// its merge base, so that its diff stays readable.
func (m *MergeRequests) Close(ctx context.Context, p domain.Principal, name domain.RepoName, number int64) (domain.MergeRequest, error) {
	repo, err := m.writeAccess(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	unlock, err := m.lockRepo(ctx, repo.ID) // a merge and a close of one request exclude each other
	if err != nil {
		return domain.MergeRequest{}, err
	}
	defer unlock()
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repo.ID, number)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		if !mr.IsOpen() {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
		}
		if mr, err = m.withHead(ctx, repo.ID, mr); err != nil {
			return domain.MergeRequest{}, err
		}
		_, base, err := m.rangeOf(ctx, repo.ID, mr)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		hadAutoMerge := mr.AutoMerge != nil
		mr.AutoMerge = nil
		mr.State, mr.BaseID, mr.UpdatedAt = domain.MRStateClosed, base, m.clock.Now().UTC()
		err = m.store.Update(ctx, repo.ID, mr)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.MergeRequest{}, fmt.Errorf("close !%d of %q: %w", number, name, err)
		}
		log := zerowrap.FromCtx(ctx)
		log.Info().Str("repo", name.String()).Int64("number", number).
			Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("merge request closed")
		recordActivity(ctx, m.meta, repo, mr.UpdatedAt)
		record(ctx, m.journal, journalMR(domain.JournalMergeRequestClosed, domain.AuthorName(p), repo.ID, mr, mr.UpdatedAt))
		m.bus.Publish(ctx, domain.MergeRequestClosed{MergeRequest: mr, At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		if hadAutoMerge {
			m.bus.Publish(ctx, domain.MergeRequestAutoMergeCancelled{MergeRequest: mr, Reason: "closed", At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		}
		if m.links != nil {
			m.links.OnMergeRequestSettled(ctx, repo, mr)
		}
		if m.pulls != nil {
			m.pulls.OnPullRequest(ctx, name, repo.ID, ports.PullRequestEvent{Number: number, Action: domain.PullClosed, Target: mr.Target, Head: mr.HeadID, Base: mr.BaseID}, p)
		}
		return mr, nil
	}
	return domain.MergeRequest{}, fmt.Errorf("close !%d of %q: %w", number, name, domain.ErrConflict)
}

// MarkRead records the head the reviewer has read, for the since-last-read diff
// of Get. The principal needs mr:write. A zero head means the current head of
// the source branch (the stored one for a merged or closed request); one that
// is not a commit of the repository gives domain.ErrInvalid. It returns the
// head recorded.
func (m *MergeRequests) MarkRead(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, head domain.ObjectID) (domain.ObjectID, error) {
	repo, err := m.writeAccess(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.ObjectID{}, err
	}
	mr, err := m.store.Get(ctx, repo.ID, number)
	if err != nil {
		return domain.ObjectID{}, err
	}
	if head.IsZero() {
		if mr, err = m.withHead(ctx, repo.ID, mr); err != nil {
			return domain.ObjectID{}, err
		}
		if head = mr.HeadID; head.IsZero() {
			return domain.ObjectID{}, fmt.Errorf("%w: the source branch %q no longer exists, give a head", domain.ErrPreconditionFailed, mr.Source)
		}
	} else {
		var v domain.Violations
		switch ok, err := m.git.HasCommit(ctx, repo.ID, head); {
		case err != nil:
			return domain.ObjectID{}, err
		case !ok:
			v.Add("head_id", fmt.Sprintf("%s is not a commit of the repository", head))
			return domain.ObjectID{}, v.Err()
		}
	}
	if err := m.store.SetRead(ctx, name, repo.ID, number, head); err != nil {
		return domain.ObjectID{}, err
	}
	return head, nil
}

// Merge merges an open merge request, publishes MergeRequestMerged then a
// PushEvent for the target branch, and returns the merged request. The
// principal needs mr:merge. Merges of one repository run one at a time.
//
// It fails with domain.ErrInvalid for a zero head, and with
// domain.ErrPreconditionFailed when the request is not open, the mode is not
// allowed by the settings of the repository, the source branch no longer
// points to the head ("branch moved, read again") or is gone, the target is
// gone, the mode's own condition does not hold (see below), or the branch
// brings nothing. Checks on the head must pass: none may be failed, queued
// or running; a head with no checks may be merged. params.IgnoreChecks bypasses
// this requirement and needs mr:force-merge.
//
// The conditions are always checked with Git, under the lock, never from the
// stored mergeability. A fast-forward needs the target to be an ancestor of
// the head (the author rebases and pushes again) and moves the target to the
// head, with the old value as a precondition. A squash and a merge commit need
// the head to merge cleanly into the target (a behind branch is fine). A squash
// writes one commit with the merged tree, the target as parent and the author
// and message of domain.NewSquashCommit; a merge commit has two parents (the
// target, then the head) and the message of domain.NewMergeCommit. Both are
// signed by the instance key and move the target the same way.
//
// With DeleteSource the merge is also refused, before anything changes, when
// the source is the default branch or still used by another open request
// after retargeting eligible children.
//
// The merge and child retargets run before Merge returns, under the lock. Afterwards,
// off the request path and without the lock: the deletion of the source branch
// (if it still points to the head; a failure is logged and leaves the branch),
// MergeRequestMerged, child edit notifications, then a PushEvent (which carries
// the deletion too), and
// the CI and mergeability hooks. Wait waits for them. SourceDeleted therefore
// only says that the deletion was requested.
func (m *MergeRequests) Merge(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, params ports.MergeParams) (ports.MergeResult, error) {
	mr, err := m.mergeAs(ctx, p, name, number, params, mergeOpts{})
	return ports.MergeResult{MergeRequest: mr, SourceDeleted: err == nil && params.DeleteSource}, err
}

// maxConflictPathsShown is how many conflicting paths a refusal lists.
const maxConflictPathsShown = 5

// checkMode is the authoritative per-mode check of a merge, done with Git. It
// returns the tree a squash or merge commit gets (zero for a fast-forward).
func (m *MergeRequests) checkMode(ctx context.Context, id domain.RepoID, mr domain.MergeRequest, mode domain.MergeMode, tip, head domain.ObjectID) (domain.ObjectID, error) {
	if mode == domain.MergeModeFastForward {
		ok, err := m.git.IsAncestor(ctx, id, tip, head)
		if err != nil {
			return domain.ObjectID{}, err
		}
		if !ok {
			return domain.ObjectID{}, fmt.Errorf("%w: the target has moved: rebase and push again, or merge with squash or a merge commit", domain.ErrPreconditionFailed)
		}
		return domain.ObjectID{}, nil
	}
	res, err := m.git.MergeTree(ctx, id, tip, head)
	if err != nil {
		return domain.ObjectID{}, err
	}
	res = res.Bounded()
	if !res.Clean {
		what := "no common history"
		if len(res.ConflictPaths) > 0 {
			shown := res.ConflictPaths
			if len(shown) > maxConflictPathsShown {
				shown = shown[:maxConflictPathsShown]
			}
			what = strings.Join(shown, ", ")
			if len(shown) < len(res.ConflictPaths) || res.Truncated {
				what += ", ..."
			}
		}
		return domain.ObjectID{}, fmt.Errorf("%w: conflicts with %s: %s: rebase and push again", domain.ErrPreconditionFailed, mr.Target, what)
	}
	return res.Tree, nil
}

type mergeOpts struct {
	auto *autoMergeOpts
}

type autoMergeOpts struct {
	// repoID is the repository the evaluator read the intent in.
	repoID   domain.RepoID
	intent   *domain.AutoMerge
	tokens   ports.TokenStore
	activity ports.CIActivity
}

func checkExpectedTarget(mr domain.MergeRequest, expected string) error {
	if expected != "" && expected != mr.Target {
		return fmt.Errorf("%w: !%d now targets %s, not %s: review again", domain.ErrPreconditionFailed, mr.Number, mr.Target, expected)
	}
	return nil
}

var errAutoMergeWait = errors.New("auto-merge is waiting for checks")

func (m *MergeRequests) mergeAs(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, params ports.MergeParams, opts mergeOpts) (domain.MergeRequest, error) {
	// The repository is resolved from its name once, at the edge (an
	// auto-merge already holds its ID), and carried by ID from then on.
	var repoID domain.RepoID
	if opts.auto == nil {
		repo, err := m.writable(ctx, p, name, domain.ScopeMRMerge)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		repoID = repo.ID
		if params.IgnoreChecks {
			if err := scopeAccess(p, repo, domain.ScopeMRForceMerge); err != nil {
				return domain.MergeRequest{}, err
			}
		}
	} else {
		repoID = opts.auto.repoID
	}
	mode := params.Mode
	if mode == "" {
		mode = domain.MergeModeFastForward
	}
	var v domain.Violations
	if _, err := domain.ParseMergeMode(mode.String()); err != nil {
		v.Add("mode", "is not a merge mode")
	}
	if params.HeadID.IsZero() {
		v.Add("head_id", "is required")
	}
	if err := v.Err(); err != nil {
		return domain.MergeRequest{}, err
	}

	unlock, err := m.lockRepo(ctx, repoID)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	var once sync.Once
	release := func() { once.Do(unlock) }
	defer release()

	mr, err := m.store.Get(ctx, repoID, number)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	if err := checkExpectedTarget(mr, params.ExpectedTarget); err != nil {
		return domain.MergeRequest{}, err
	}
	if opts.auto != nil && (mr.AutoMerge == nil || opts.auto.intent == nil || *mr.AutoMerge != *opts.auto.intent) {
		return domain.MergeRequest{}, errAutoMergeWait
	}
	if opts.auto != nil {
		p, err = enablerCanMerge(ctx, opts.auto.tokens, opts.auto.intent, mr, repoID, m.clock.Now())
		if err != nil {
			return domain.MergeRequest{}, err
		}
	}
	// A merge moves the target and may delete the source: a token limited to
	// branch prefixes may do so only within them.
	if !p.AllowsRef("refs/heads/" + mr.Target) {
		return domain.MergeRequest{}, fmt.Errorf("%w: this token may not write %s", domain.ErrForbidden, mr.Target)
	}
	if params.DeleteSource && !p.AllowsRef("refs/heads/"+mr.Source) {
		return domain.MergeRequest{}, fmt.Errorf("%w: this token may not write %s", domain.ErrForbidden, mr.Source)
	}
	if !mr.IsOpen() {
		return domain.MergeRequest{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
	}
	if mr.IsDraft() {
		return domain.MergeRequest{}, fmt.Errorf("%w: !%d is a draft: mark it ready for review first", domain.ErrPreconditionFailed, number)
	}
	// The settings are read again under the lock, by ID: a change applies at
	// once, and a repository deleted meanwhile (or replaced under its name)
	// is domain.ErrNotFound.
	repo, err := m.meta.GetByID(ctx, repoID)
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.MergeRequest{}, err
		}
		return domain.MergeRequest{}, fmt.Errorf("get repository %q: %w", name, err)
	}
	name = repo.Name
	if repo.Archived {
		return domain.MergeRequest{}, domain.ErrArchived
	}
	settings := repo.EffectiveSettings()
	if !settings.Allows(mode) {
		return domain.MergeRequest{}, fmt.Errorf("%w: the %s merge mode is not allowed in %s", domain.ErrPreconditionFailed, mode, name)
	}

	head, err := m.branchOrZero(ctx, repoID, mr.Source)
	switch {
	case err != nil:
		return domain.MergeRequest{}, err
	case head.IsZero():
		return domain.MergeRequest{}, fmt.Errorf("%w: the source branch %q no longer exists", domain.ErrPreconditionFailed, mr.Source)
	case head != params.HeadID:
		return domain.MergeRequest{}, fmt.Errorf("%w: branch moved, read again: %q is at %s, not %s", domain.ErrPreconditionFailed, mr.Source, head, params.HeadID)
	}
	tip, err := m.branchOrZero(ctx, repoID, mr.Target)
	switch {
	case err != nil:
		return domain.MergeRequest{}, err
	case tip.IsZero():
		return domain.MergeRequest{}, fmt.Errorf("%w: the target branch %q no longer exists", domain.ErrPreconditionFailed, mr.Target)
	case tip == head:
		return domain.MergeRequest{}, fmt.Errorf("%w: nothing to merge, %q already is at %s", domain.ErrPreconditionFailed, mr.Target, head)
	}
	// A head behind the target (or at it) has nothing to merge, in any mode.
	if behind, err := m.git.IsAncestor(ctx, repoID, head, tip); err != nil {
		return domain.MergeRequest{}, err
	} else if behind {
		return domain.MergeRequest{}, fmt.Errorf("%w: nothing to merge, %q already contains %s", domain.ErrPreconditionFailed, mr.Target, head)
	}
	if opts.auto != nil && opts.auto.activity != nil && !opts.auto.activity.Settled(ctx, repoID, number) {
		return domain.MergeRequest{}, errAutoMergeWait
	}
	tree, err := m.checkMode(ctx, repoID, mr, mode, tip, head)
	if err != nil {
		if opts.auto != nil && errors.Is(err, domain.ErrPreconditionFailed) {
			return domain.MergeRequest{}, errAutoMergeWait
		}
		return domain.MergeRequest{}, err
	}
	if opts.auto != nil && !settings.AllowAutoMerge {
		return domain.MergeRequest{}, fmt.Errorf("%w: auto-merge is off in %s", domain.ErrPreconditionFailed, name)
	}
	if !params.IgnoreChecks || opts.auto != nil {
		checks, err := m.readMergeChecks(ctx, repoID, head)
		if err == nil {
			err = checksPolicy(checks)
		}
		if err != nil {
			if opts.auto != nil && errors.Is(err, domain.ErrPreconditionFailed) {
				return domain.MergeRequest{}, errAutoMergeWait
			}
			return domain.MergeRequest{}, err
		}
		if opts.auto != nil && !hasSuccessfulCheck(checks) {
			return domain.MergeRequest{}, errAutoMergeWait
		}
	}
	plan, err := m.planChildren(ctx, repoID, mr)
	if err != nil {
		if params.DeleteSource {
			return domain.MergeRequest{}, err
		}
		log := zerowrap.FromCtx(ctx)
		log.Warn().Err(err).Str("repo", name.String()).Int64("parent", number).
			Msg("merge requests on the merged branch not retargeted")
	}
	if params.DeleteSource {
		if err := m.checkDeletable(ctx, name, repoID, mr, plan); err != nil {
			return domain.MergeRequest{}, err
		}
	}

	merged, err := m.moveTarget(ctx, repoID, mr, mode, tip, head, tree, p)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	m.recordPush(ctx, name, repoID) // the target moved, whatever happens next
	mr, err = m.markMerged(ctx, name, repoID, number, mode, tip, head, merged, opts.auto != nil)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Str("repo", name.String()).Int64("number", number).Str("mode", mode.String()).
		Str("target", mr.Target).Str("commit", merged.String()).
		Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("merge request merged")

	children := m.retargetChildren(ctx, repoID, mr, plan)

	// The merge is done and recorded. The rest runs without the lock and after
	// the caller got its answer.
	release()
	bg := context.WithoutCancel(ctx)
	m.after.Add(1)
	go func() {
		defer m.after.Done()
		defer logPanic(zerowrap.FromCtx(bg).WithField("repo", name.String()).WithField("number", number), "post-merge side effects panicked")
		if m.afterGate != nil {
			m.afterGate()
		}
		m.afterMerge(bg, p, repo, mr, head, tip, merged, params.DeleteSource, children)
	}()
	return mr, nil
}

// afterMerge is what follows a merge off the request path: errors are logged,
// never returned. mr is the merged request, tip the old target and merged the
// new one.
func (m *MergeRequests) afterMerge(ctx context.Context, p domain.Principal, repo domain.Repo, mr domain.MergeRequest, head, tip, merged domain.ObjectID, deleteSource bool, children []mrEdit) {
	if m.links != nil {
		m.links.OnMerged(ctx, p, repo, mr)
	}
	name := repo.Name
	updates := []domain.RefUpdate{{Old: tip.String(), New: merged.String(), Ref: "refs/heads/" + mr.Target}}
	if deleteSource && m.deleteSource(ctx, p, name, repo.ID, mr, head) {
		updates = append(updates, domain.RefUpdate{Old: head.String(), New: domain.ZeroOID, Ref: "refs/heads/" + mr.Source})
	}
	at := mr.UpdatedAt
	recordActivity(ctx, m.meta, repo, at)
	record(ctx, m.journal, journalMR(domain.JournalMergeRequestMerged, domain.AuthorName(p), repo.ID, mr, at))
	m.bus.Publish(ctx, domain.MergeRequestMerged{MergeRequest: mr, Auto: mr.AutoMerged, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	for _, child := range children {
		m.notifyEdit(ctx, p, repo, child)
	}
	m.bus.Publish(ctx, domain.PushEvent{
		Repo: name, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt, Updates: updates,
	})
	if m.mirror != nil {
		m.mirror.OnPush(ctx, repo.ID, updates) // marks dirty only; never blocks
	}
	if m.langs != nil {
		m.langs.OnRepoChanged(ctx, repo.ID) // marks only; never blocks
	}
	if m.pulls != nil {
		m.pulls.OnPullRequest(ctx, name, repo.ID, ports.PullRequestEvent{Number: mr.Number, Action: domain.PullClosed, Target: mr.Target, Head: mr.HeadID, Base: mr.BaseID, Merged: true}, p)
	}
	if m.ci != nil {
		// GitHub runs the "push" workflows of a merge, with the owner as actor;
		// the run is trusted with what the merging principal may read.
		m.ci.OnMerge(ctx, name, repo.ID, updates, p)
	}
	if m.mergeab != nil {
		m.mergeab.OnBranchesMoved(ctx, repo.ID, updates) // the other requests of the moved target
	}
	if m.links != nil {
		m.links.OnBranchesMoved(ctx, p, repo.ID, updates) // open requests whose source moved
	}
}

// deleteSource deletes the source branch of a merged request if it is still
// head and still unused, and reports whether it did. The eligibility is checked
// again and the branch deleted in one critical section of the merge lock: a
// request opened on the branch since the merge, or a push to it, keeps it. The
// record of who pushed the branch goes only after a deletion, and only if it
// still names head.
func (m *MergeRequests) deleteSource(ctx context.Context, p domain.Principal, name domain.RepoName, id domain.RepoID, mr domain.MergeRequest, head domain.ObjectID) bool {
	log := zerowrap.FromCtx(ctx).With().Str("repo", name.String()).Int64("number", mr.Number).Str("branch", mr.Source).Logger()
	unlock, err := m.lockRepo(ctx, id)
	if err != nil {
		log.Warn().Err(err).Msg("source branch kept after the merge")
		return false
	}
	defer unlock()
	if err := m.checkDeletable(ctx, name, id, mr, nil); err != nil {
		log.Warn().Err(err).Msg("source branch kept after the merge")
		return false
	}
	if err := m.git.DeleteBranch(ctx, id, mr.Source, head); err != nil {
		log.Warn().Err(err).Msg("source branch kept after the merge")
		return false
	}
	if m.tips != nil {
		if err := m.tips.DeleteRefTipIf(ctx, name, id, "refs/heads/"+mr.Source, head.String()); err != nil && !errors.Is(err, domain.ErrNotFound) {
			log.Warn().Err(err).Msg("the record of the source branch was kept")
		}
	}
	log.Info().Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("source branch deleted after the merge")
	return true
}

// WhileOpen implements ports.PullGate: fn runs under the merge lock, so a
// close or a merge of the request cannot complete in the middle of it, and not
// at all when the request is no longer open.
func (m *MergeRequests) WhileOpen(ctx context.Context, id domain.RepoID, number int64, fn func() error) error {
	unlock, err := m.lockRepo(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	mr, err := m.store.Get(ctx, id, number)
	if err != nil {
		return err
	}
	if !mr.IsOpen() {
		return fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
	}
	return fn()
}

// readMergeChecks reads one snapshot, classifying an incomplete result as a
// failed precondition rather than treating it as a passing set of checks.
func (m *MergeRequests) readMergeChecks(ctx context.Context, repoID domain.RepoID, head domain.ObjectID) ([]domain.CICheck, error) {
	if m.checks == nil {
		return nil, nil
	}
	checks, err := m.checks.CommitChecks(ctx, repoID, head.String())
	if errors.Is(err, domain.ErrResourceExhausted) {
		return nil, fmt.Errorf("%w: too many checks to tell whether they passed: %v", domain.ErrPreconditionFailed, err)
	}
	if err != nil {
		return nil, fmt.Errorf("read the checks of %s: %w", head, err)
	}
	return checks, nil
}

func hasSuccessfulCheck(checks []domain.CICheck) bool {
	for _, check := range checks {
		if check.Status == domain.CICompleted && check.Conclusion == domain.CISuccess {
			return true
		}
	}
	return false
}

// checksPolicy requires every check to have ended as success, skipped or
// neutral. Queued and running checks block too; an empty set is allowed.
func checksPolicy(checks []domain.CICheck) error {
	var failing, pending []string
	for _, c := range checks {
		switch {
		case c.Status != domain.CICompleted:
			pending = append(pending, c.Name)
		case !c.Conclusion.PassesMerge():
			failing = append(failing, c.Name)
		}
	}
	switch {
	case len(failing) > 0:
		return fmt.Errorf("%w: failing checks block the merge: %s (merge with --ignore-checks, needs the mr:force-merge scope)", domain.ErrPreconditionFailed, strings.Join(failing, ", "))
	case len(pending) > 0:
		return fmt.Errorf("%w: checks have not finished: %s", domain.ErrPreconditionFailed, strings.Join(pending, ", "))
	}
	return nil
}

// checkDeletable refuses to delete the source branch of mr when it is the
// default branch or the source or target of another open request. Before the
// merge, retargetable children do not count as users of the source branch.
// It runs under the merge lock, which Create also holds.
func (m *MergeRequests) checkDeletable(ctx context.Context, name domain.RepoName, id domain.RepoID, mr domain.MergeRequest, plan *childPlan) error {
	def, _, err := m.repos.DefaultBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("default branch of %q: %w", name, err)
	}
	if mr.Source == def {
		return fmt.Errorf("%w: %q is the default branch of %s: it cannot be deleted", domain.ErrPreconditionFailed, mr.Source, name)
	}
	if plan == nil {
		open, err := m.store.ListOpen(ctx, id)
		if err != nil {
			return fmt.Errorf("list open merge requests in %q: %w", name, err)
		}
		plan = &childPlan{open: open}
	}
	for _, o := range plan.open {
		if o.Number == mr.Number {
			continue
		}
		_, retargetable := plan.eligible[o.Number]
		if o.Source == mr.Source || (o.Target == mr.Source && !retargetable) {
			return fmt.Errorf("%w: !%d still uses %q: it cannot be deleted", domain.ErrPreconditionFailed, o.Number, mr.Source)
		}
	}
	return nil
}

// recordPush does for a merge what Pushes.Record does for a push, as the merge
// moved a branch: it sets pushed_at and queues the maintenance of the
// repository. The target already moved, so a failure is logged, not returned,
// and the caller giving up does not stop it.
func (m *MergeRequests) recordPush(ctx context.Context, name domain.RepoName, id domain.RepoID) {
	ctx = context.WithoutCancel(ctx)
	if _, err := touchPushedAt(ctx, m.meta, name, id, m.clock.Now().UTC()); err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("repo", name.String()).Msg("record pushed_at after a merge")
	}
	m.maint.Schedule(ctx, id)
}

// moveTarget moves the target branch from tip to the head (fast-forward) or to
// a new signed squash or merge commit with the given tree, and returns the new tip.
func (m *MergeRequests) moveTarget(ctx context.Context, id domain.RepoID, mr domain.MergeRequest, mode domain.MergeMode, tip, head, tree domain.ObjectID, p domain.Principal) (domain.ObjectID, error) {
	newTip := head
	switch mode {
	case domain.MergeModeMerge:
		commit := domain.NewMergeCommit(mr, tree, tip, head, m.committer, m.clock.Now())
		armored, err := m.signer.Sign(commit.Payload())
		if err != nil {
			return domain.ObjectID{}, fmt.Errorf("sign the merge commit of !%d in %q: %w", mr.Number, mr.Repo, err)
		}
		if newTip, err = m.git.WriteCommit(ctx, id, commit.Signed(armored)); err != nil {
			return domain.ObjectID{}, err
		}
	case domain.MergeModeSquash:
		commits, more, err := m.git.ListRange(ctx, id, tip, head, domain.MaxSquashCommits)
		if err != nil {
			return domain.ObjectID{}, err
		}
		if more {
			return domain.ObjectID{}, fmt.Errorf("%w: the branch has more than %d commits to squash", domain.ErrPreconditionFailed, domain.MaxSquashCommits)
		}
		commit := domain.NewSquashCommit(mr, tree, tip, commits, m.committer, m.clock.Now())
		armored, err := m.signer.Sign(commit.Payload())
		if err != nil {
			return domain.ObjectID{}, fmt.Errorf("sign the squash commit of !%d in %q: %w", mr.Number, mr.Repo, err)
		}
		if newTip, err = m.git.WriteCommit(ctx, id, commit.Signed(armored)); err != nil {
			return domain.ObjectID{}, err
		}
	}
	// The target is the merger's from the moment it moves: recorded before it
	// does, under the merge lock (domain.CIRefTip). The run shows the owner, as a
	// merge's push does on GitHub.
	if err := recordRefTips(ctx, m.tips, mr.Repo, id, []domain.RefUpdate{{Old: tip.String(), New: newTip.String(), Ref: "refs/heads/" + mr.Target}},
		domain.AuthorName(domain.Owner()), domain.PusherOf(p), domain.TrustedActor(p)); err != nil {
		return domain.ObjectID{}, err
	}
	err := m.git.UpdateBranch(ctx, id, mr.Target, tip, newTip)
	if errors.Is(err, domain.ErrConflict) {
		return domain.ObjectID{}, fmt.Errorf("%w: the target branch %q moved during the merge, try again", domain.ErrPreconditionFailed, mr.Target)
	}
	if err != nil {
		return domain.ObjectID{}, err
	}
	return newTip, nil
}

// markMerged records the merge. The target already moved, so a write that
// loses a race (a comment added meanwhile) is repeated on the fresh request.
func (m *MergeRequests) markMerged(ctx context.Context, name domain.RepoName, repoID domain.RepoID, number int64, mode domain.MergeMode, base, head, merged domain.ObjectID, auto bool) (domain.MergeRequest, error) {
	// The merge must be recorded even when the caller gives up.
	ctx = context.WithoutCancel(ctx)
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repoID, number)
		if err != nil {
			return domain.MergeRequest{}, fmt.Errorf("record the merge of !%d in %q: %w", number, name, err)
		}
		mr.AutoMerge, mr.AutoMerged = nil, auto
		mr.State, mr.HeadID, mr.BaseID, mr.MergedCommitID, mr.MergeMode = domain.MRStateMerged, head, base, merged, mode
		mr.UpdatedAt = m.clock.Now().UTC()
		err = m.store.Update(ctx, repoID, mr)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return domain.MergeRequest{}, fmt.Errorf("record the merge of !%d in %q: %w", number, name, err)
		}
		return mr, nil
	}
	log := zerowrap.FromCtx(ctx)
	log.Error().Str("repo", name.String()).Int64("number", number).Str("commit", merged.String()).
		Msg("the target branch moved but the merge request could not be marked merged")
	return domain.MergeRequest{}, fmt.Errorf("record the merge of !%d in %q: %w", number, name, domain.ErrConflict)
}

// EditComment changes only the author's text, preserving the immutable verdict.
func (m *MergeRequests) EditComment(ctx context.Context, p domain.Principal, name domain.RepoName, number, commentID int64, text string) (domain.Comment, error) {
	return m.changeComment(ctx, p, name, number, commentID, text, false)
}

// DeleteComment removes text but retains the anchor, ID and verdict. Repeated deletion is a no-op.
func (m *MergeRequests) DeleteComment(ctx context.Context, p domain.Principal, name domain.RepoName, number, commentID int64) (domain.Comment, error) {
	return m.changeComment(ctx, p, name, number, commentID, "", true)
}

func (m *MergeRequests) changeComment(ctx context.Context, p domain.Principal, name domain.RepoName, number, commentID int64, text string, remove bool) (domain.Comment, error) {
	repo, err := m.writable(ctx, p, name, domain.ScopeMRWrite)
	if err != nil {
		return domain.Comment{}, err
	}
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repo.ID, number)
		if err != nil {
			return domain.Comment{}, err
		}
		c, err := m.store.GetComment(ctx, repo.ID, number, commentID)
		if err != nil {
			return domain.Comment{}, err
		}
		if !mr.IsOpen() {
			return domain.Comment{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
		}
		if domain.AuthorName(p) != c.Author {
			return domain.Comment{}, fmt.Errorf("%w: only the author of a note can edit or delete it", domain.ErrForbidden)
		}
		if c.Deleted {
			if remove {
				return c, nil
			}
			return domain.Comment{}, fmt.Errorf("%w: the note was deleted", domain.ErrPreconditionFailed)
		}
		parsed, err := domain.ParsePlainText(text)
		var v domain.Violations
		if err != nil {
			v.AddErr("text", err)
		} else if !remove && parsed.IsBlank() && c.Verdict == domain.VerdictNone {
			v.Add("text", "is required")
		}
		if err := v.Err(); err != nil {
			return domain.Comment{}, err
		}
		if !remove && parsed == c.Text {
			return c, nil
		}
		c.Text, c.Deleted, c.EditedAt = parsed, remove, m.clock.Now().UTC()
		mr.UpdatedAt = c.EditedAt
		if err := m.store.SaveComment(ctx, repo.ID, mr, c); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.Comment{}, fmt.Errorf("save note %d of !%d in %q: %w", commentID, number, name, err)
		}
		log := zerowrap.FromCtx(ctx)
		log.Info().Str("repo", name.String()).Int64("number", number).Int64("comment", c.ID).Bool("deleted", remove).Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("comment changed")
		if remove {
			m.bus.Publish(ctx, domain.CommentDeleted{Repo: name, Number: number, Comment: c, At: c.EditedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		} else {
			m.bus.Publish(ctx, domain.CommentEdited{Repo: name, Number: number, Comment: c, At: c.EditedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		}
		if m.links != nil {
			m.links.OnMergeRequestChanged(ctx, p, repo, number)
		}
		return c, nil
	}
	return domain.Comment{}, fmt.Errorf("save note %d of !%d in %q: %w", commentID, number, name, domain.ErrConflict)
}

// replyRoot returns the note a reply targets, or a violation when it is
// missing, itself a reply, or deleted.
func (m *MergeRequests) replyRoot(ctx context.Context, repoID domain.RepoID, number, id int64) (domain.Comment, error) {
	root, err := m.store.GetComment(ctx, repoID, number, id)
	var v domain.Violations
	switch {
	case errors.Is(err, domain.ErrNotFound):
		v.Add("reply_to", fmt.Sprintf("no note ^%d", id))
	case err != nil:
		return domain.Comment{}, err
	case root.IsReply() || root.Deleted:
		v.Add("reply_to", "must name a non-deleted root note")
	}
	if err := v.Err(); err != nil {
		return domain.Comment{}, err
	}
	return root, nil
}

// Compare lists at most ports.MaxCompareCommits source commits absent from target. Unlike bounded
// history intersection, ancestry remains accurate even for deep histories.
func (m *MergeRequests) Compare(ctx context.Context, p domain.Principal, repo domain.RepoName, target, source domain.ObjectID) (ports.CompareResult, error) {
	r, err := m.readable(ctx, p, repo)
	if err != nil {
		return ports.CompareResult{}, err
	}
	if target == source {
		return ports.CompareResult{Exact: true}, nil
	}
	ancestor, err := m.git.IsAncestor(ctx, r.ID, target, source)
	if err != nil {
		return ports.CompareResult{}, err
	}
	commits, more, err := m.git.ListRange(ctx, r.ID, target, source, ports.MaxCompareCommits)
	if err != nil {
		return ports.CompareResult{}, err
	}
	verifyCommits(ctx, m.verifier, r.ID, commits)
	return ports.CompareResult{Ahead: commits, Behind: !ancestor, Exact: !more}, nil
}

// PushSummary detects rewrites by ancestry, not log ordering, and counts at
// most ports.MaxPushSummaryCommits new commits. More distinguishes a longer range from a rewrite.
func (m *MergeRequests) PushSummary(ctx context.Context, p domain.Principal, repo domain.RepoName, oldHead, newTip domain.ObjectID) (ports.PushSummary, error) {
	r, err := m.readable(ctx, p, repo)
	if err != nil {
		return ports.PushSummary{}, err
	}
	if oldHead == newTip {
		return ports.PushSummary{}, nil
	}
	ancestor, err := m.git.IsAncestor(ctx, r.ID, oldHead, newTip)
	if err != nil {
		return ports.PushSummary{}, err
	}
	if !ancestor {
		return ports.PushSummary{Rewritten: true}, nil
	}
	commits, more, err := m.git.ListRange(ctx, r.ID, oldHead, newTip, ports.MaxPushSummaryCommits)
	if err != nil {
		return ports.PushSummary{}, err
	}
	return ports.PushSummary{Count: len(commits), More: more}, nil
}

// WithMergeLock serializes fn with the merges and closes of the repository of
// ID id.
func (m *MergeRequests) WithMergeLock(ctx context.Context, id domain.RepoID, fn func() error) error {
	unlock, err := m.lockRepo(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}
