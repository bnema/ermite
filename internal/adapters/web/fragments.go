// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// liveStream turns the events of Watch into the fragments one page shows.
type liveStream struct {
	s        *Server
	repo     string // "" on the home page
	forOwner bool   // the owner topic: view is one of the owner pages
	view     string // the page shown: "summary", "mr", "run", "inbox"…
	ref      string // mr: the source branch of the merge request shown
	head     string // mr: the head of the merge request shown
	n        string // mr: the number of the merge request shown; run: the run id
	job      string // job: the id of the job shown
	target   string // mr: the target branch of the merge request shown
	// headRuns says, on a merge request page, whether a run is one of the
	// head shown (its checks are on that head); a job event does not carry
	// its commit, so its run is read once. One stream reads it, no lock.
	headRuns map[int64]bool
	// mergeChecksHTML is the last merge-form part sent, not sent again unchanged.
	mergeChecksHTML string
}

// maxHeadRuns bounds headRuns: past it the map starts again.
const maxHeadRuns = 256

// renderFragment renders a component to the data of an event.
func renderFragment(ctx context.Context, event string, c templ.Component) (fragment, error) {
	var b bytes.Buffer
	if err := c.Render(ctx, &b); err != nil {
		return fragment{}, err
	}
	return fragment{event: event, html: b.String()}, nil
}

var gap = []fragment{{event: "gap", html: "gap"}}

// refresh asks a page with live regions to read itself again. It is constant:
// rendering the signal reads no store and calls no use case.
var refresh = []fragment{{event: "refresh", html: "refresh"}}

// liveEvent reports whether the event of a watch is one the pages follow: a
// gap, or one of the events of the forge. The use case may send others, which
// no page shows and no stream carries, not even their id.
func liveEvent(we ports.WatchEvent) bool {
	if we.Gap {
		return true
	}
	switch we.Event.(type) {
	case domain.ReleasePublished, domain.ReleaseUpdated, domain.ReleaseDeleted, domain.ReleaseUnpublished,
		domain.RepoCreated, domain.RepoUpdated, domain.RepoDeleted, domain.RepoRenamed, domain.PushEvent,
		domain.MergeRequestEdited, domain.MergeRequestOpened, domain.MergeRequestMerged, domain.MergeRequestClosed, domain.MergeRequestReady, domain.MergeRequestAutoMergeEnabled, domain.MergeRequestAutoMergeCancelled, domain.MergeRequestMergeability, domain.CommentAdded, domain.CommentEdited, domain.CommentDeleted, domain.CommentResolved,
		domain.RunUpdated, domain.JobUpdated,
		domain.IssueEdited, domain.IssueOpened, domain.IssueResolved, domain.IssueClosed, domain.IssueReopened, domain.IssueCommented, domain.IssueSubmitted, domain.IssuePendingRemoved, domain.IssueReferenced,
		domain.DependencyUpdatesFound, domain.DependencyUpdatesChanged, domain.JournalUpdated:
		return true
	}
	return false
}

// render returns the fragments for an event, none when it changes nothing on
// the page.
func (l *liveStream) render(ctx context.Context, we ports.WatchEvent) ([]fragment, error) {
	if we.Gap {
		return gap, nil
	}
	if we.Event == nil {
		return nil, nil
	}
	if l.forOwner {
		return l.owner(ctx, we.Event), nil
	}
	if l.repo == "" {
		return l.home(ctx, we.Event), nil
	}
	return l.repoPage(ctx, we)
}

// repoByName reads a repository as the caller of the request. A name that is
// not valid is a repository that is not there.
func (l *liveStream) repoByName(ctx context.Context, rawName string) (ports.RepoView, error) {
	name, err := domain.ParseRepoName(rawName)
	if err != nil {
		return ports.RepoView{}, domain.ErrNotFound
	}
	return l.s.repoView(ctx, name)
}

// home asks the home page to read itself again when the event changes a row of
// its list or, for the owner, a count of the navigation. It reads nothing and
// the signal names nothing: the page is read with the rights of its reader.
func (l *liveStream) home(ctx context.Context, ev domain.Event) []fragment {
	switch e := ev.(type) {
	case domain.RepoCreated, domain.RepoUpdated, domain.RepoDeleted, domain.RepoRenamed, domain.PushEvent,
		domain.MergeRequestEdited, domain.MergeRequestOpened, domain.MergeRequestMerged, domain.MergeRequestClosed, domain.MergeRequestReady,
		domain.MergeRequestAutoMergeEnabled, domain.MergeRequestAutoMergeCancelled, domain.CommentAdded, domain.CommentEdited,
		domain.IssueEdited, domain.IssueOpened, domain.IssueResolved, domain.IssueClosed, domain.IssueReopened, domain.IssueCommented,
		domain.ReleasePublished, domain.ReleaseUpdated, domain.ReleaseDeleted, domain.ReleaseUnpublished,
		domain.RunUpdated: // the CI state of the row
		return refresh
	case domain.JobUpdated:
		if e.Job.Phase == domain.CIPhaseEnded {
			return refresh // a failed job turns the state to failing
		}
	}
	if l.s.cfg.Inbox != nil && SignedIn(ctx) && navCountEvent(ev) {
		return refresh
	}
	return nil
}

// repoPage handles the events of the topic of one repository.
//
//hexcheck:ignore suspicious-business-logic-in-adapter routes repository events to the fragments of the page they change; display only
func (l *liveStream) repoPage(ctx context.Context, we ports.WatchEvent) ([]fragment, error) {
	if l.view == "mr" && l.mrChanged(we.Event) {
		return refresh, nil
	}
	switch ev := we.Event.(type) {
	case domain.ReleasePublished, domain.ReleaseUpdated, domain.ReleaseDeleted, domain.ReleaseUnpublished:
		switch l.view {
		case "releases", "release", "summary":
			// Any release can move the "latest" mark, also on another's page,
			// and the latest release of the summary.
			return refresh, nil
		}
		return nil, nil
	case domain.RunUpdated:
		return l.runEvent(ctx, ev)
	case domain.JobUpdated:
		return l.jobEvent(ctx, ev)
	case domain.DependencyUpdatesChanged:
		// Bernard's batch moved: the Dependencies row of the checks.
		if l.view != "mr" || ev.Repo.String() != l.repo {
			return nil, nil
		}
		return l.mrChecks(ctx)
	case domain.RepoDeleted, domain.RepoCreated:
		// Gone, or a new repository under the same name: whatever the page
		// shows is not true any more.
		return gap, nil
	case domain.RepoRenamed:
		// The page is under the old name, which no longer resolves: reload
		// once, like for a deletion; the watch of the old name ends after
		// this event. A page already under the new name has nothing to do.
		if ev.OldName.String() == l.repo {
			return gap, nil
		}
		return nil, nil
	case domain.RepoUpdated:
		view, err := l.repoByName(ctx, l.repo)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			return gap, nil // no longer visible
		case err != nil:
			return nil, err
		case l.issueView() && (l.s.cfg.Issues == nil || !view.EffectiveSettings().IssuesEnabled()):
			return gap, nil // the re-read meets the same 404 as the stream setup
		case l.issueView():
			return refresh, nil // the default branch and the issue controls
		case l.regionView():
			return refresh, nil // the default branch, the tabs and the page controls
		case l.view == "mr":
			return refresh, nil // the merge modes, auto-merge, the default branch
		}
		return nil, nil
	case domain.MergeRequestEdited:
		if l.view == "mrs" {
			return refresh, nil // the title and the branches of its row
		}
		if l.view == "issue" && titleChanged(ev.ChangedFields) {
			return refresh, nil // the references rail shows its title
		}
		return nil, nil
	case domain.MergeRequestOpened, domain.MergeRequestMerged, domain.MergeRequestClosed:
		if l.regionView() {
			return refresh, nil // the tabs count open merge requests
		}
		return nil, nil
	case domain.MergeRequestReady:
		if l.view == "mrs" || l.view == "issue" {
			// The title and the state of its row; the references rail shows the
			// title without its draft prefix.
			return refresh, nil
		}
		return nil, nil
	case domain.MergeRequestMergeability:
		if l.view != "mr" || strconv.FormatInt(ev.Number, 10) != l.n {
			return nil, nil
		}
		return l.mrMergeability(ctx)
	case domain.MergeRequestAutoMergeEnabled, domain.MergeRequestAutoMergeCancelled,
		domain.CommentAdded, domain.CommentEdited, domain.CommentDeleted, domain.CommentResolved:
		if l.view == "mrs" {
			return refresh, nil // the time of its row
		}
		return nil, nil
	case domain.IssueEdited:
		return l.issueContentRefresh(ev.Issue.Number)
	case domain.IssueOpened, domain.IssueResolved, domain.IssueClosed, domain.IssueReopened:
		return l.issueLifecycleRefresh()
	case domain.IssueCommented:
		return l.issueContentRefresh(ev.Number)
	case domain.IssueReferenced:
		return l.issueReferenceRefresh(ev.Issue)
	case domain.PushEvent:
		switch l.view {
		case "mr":
			return l.mrPushed(ctx, ev)
		case "commits", "refs", "summary":
			return refresh, nil // rows, rail and tabs show the refs
		case "mrs":
			if branchesChanged(ev) {
				return refresh, nil // the New merge request menu lists them
			}
		}
	}
	return nil, nil
}

// branchesChanged reports whether a push created or deleted a branch.
func branchesChanged(p domain.PushEvent) bool {
	return slices.ContainsFunc(p.Updates, func(u domain.RefUpdate) bool {
		return strings.HasPrefix(u.Ref, "refs/heads/") && (u.IsCreate() || u.IsDelete())
	})
}

// isFullID reports whether s is a full commit id.
func isFullID(s string) bool { return len(s) == 40 && isCommitID(s) }

// mrChanged reports whether an event has the merge request page read itself
// again. A push and the small fragments are routed by repoPage.
func (l *liveStream) mrChanged(event domain.Event) bool {
	var number int64 // the request the event is about, 0 for none
	switch ev := event.(type) {
	case domain.MergeRequestOpened, domain.MergeRequestMerged, domain.MergeRequestClosed,
		domain.IssueOpened, domain.IssueClosed, domain.IssueResolved, domain.IssueReopened:
		return true // whichever it is: the tab counts, the linked issues
	case domain.MergeRequestEdited:
		number = ev.MergeRequest.Number
	case domain.MergeRequestReady:
		number = ev.MergeRequest.Number
	case domain.MergeRequestAutoMergeEnabled:
		number = ev.MergeRequest.Number
	case domain.MergeRequestAutoMergeCancelled:
		number = ev.MergeRequest.Number
	case domain.CommentAdded:
		number = ev.Number
	case domain.CommentEdited:
		number = ev.Number
	case domain.CommentDeleted:
		number = ev.Number
	case domain.CommentResolved:
		number = ev.Number
	case domain.IssueReferenced:
		number = ev.MergeRequest
	case domain.IssueEdited:
		// An edit does not say which requests link to the issue, only which one
		// resolved it.
		if titleChanged(ev.ChangedFields) {
			number = ev.Issue.ClosedByMergeRequest
		}
	}
	return number != 0 && strconv.FormatInt(number, 10) == l.n
}

// titleChanged reports whether an edit may have changed the title.
func titleChanged(fields []string) bool {
	return len(fields) == 0 || slices.Contains(fields, "title")
}

// An event refreshes a view when it changes something that view displays.
// The list shows issue rows and both open counts; one issue also shows its
// header, discussion and references. Only edits, comments and references use
// the issue number to select the page: lifecycle events also change a tab
// count, so they refresh every issue view. References do not change a list row.
func (l *liveStream) issueView() bool { return l.view == "issues" || l.view == "issue" }

// Edits and comments change a list row and only the issue page they belong to.
func (l *liveStream) issueContentRefresh(number int64) ([]fragment, error) {
	if !l.issueView() || l.view == "issue" && strconv.FormatInt(number, 10) != l.n {
		return nil, nil
	}
	return refresh, nil
}

// regionView reports the views that show the live repository tabs.
func (l *liveStream) regionView() bool {
	switch l.view {
	case "issues", "issue", "mrs", "releases", "release", "commits", "refs", "summary", "actions", "run", "job":
		return true
	}
	return false
}

// Lifecycle changes also move the open counts, so every page with live tabs
// refreshes.
func (l *liveStream) issueLifecycleRefresh() ([]fragment, error) {
	if !l.regionView() {
		return nil, nil
	}
	return refresh, nil
}

// A reference changes only the references of its issue, not a list row.
func (l *liveStream) issueReferenceRefresh(number int64) ([]fragment, error) {
	if l.view != "issue" || strconv.FormatInt(number, 10) != l.n {
		return nil, nil
	}
	return refresh, nil
}

// mrPushed follows a push on a merge request page: the page reads itself again
// when its source branch moved (the read has the new badge), and gets the badge
// alone when only its target did.
func (l *liveStream) mrPushed(ctx context.Context, p domain.PushEvent) ([]fragment, error) {
	if _, err := strconv.ParseInt(l.n, 10, 64); err != nil {
		return nil, nil
	}
	moved := func(branch string) bool {
		return branch != "" && slices.ContainsFunc(p.Updates, func(u domain.RefUpdate) bool { return u.Ref == "refs/heads/"+branch })
	}
	switch {
	case moved(l.ref):
		return refresh, nil
	case moved(l.target):
		return l.mrMergeability(ctx)
	}
	return nil, nil
}

// mrMergeability is the badge of the merge box, read again: the result for the
// tips as they are now, "checking" until the server has one (it then sends the
// MergeRequestMergeability that turns the badge). Nothing for a request that
// is not open.
func (l *liveStream) mrMergeability(ctx context.Context) ([]fragment, error) {
	if !SignedIn(ctx) || l.s.cfg.MergeRequests == nil {
		return nil, nil // the box is the owner's
	}
	name, err := domain.ParseRepoName(l.repo)
	if err != nil {
		return nil, nil
	}
	n, err := strconv.ParseInt(l.n, 10, 64)
	if err != nil {
		return nil, nil
	}
	m, err := l.s.cfg.MergeRequests.Mergeability(ctx, principal(ctx), name, n)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return gap, nil
	case err != nil:
		return nil, err
	case m.State == "":
		return nil, nil
	}
	f, err := renderFragment(ctx, "mr-mergeability", MRMergeabilityFragment(mergeabilityView(m, l.target)))
	return []fragment{f}, err
}

// runEvent updates the pages of CI that a RunUpdated changes: the list of
// runs, the recent actions of the summary, the run page shown, the checks. Only
// a state or a signal is sent: the events carry no log and no text of the
// workflow.
//
//hexcheck:ignore suspicious-business-logic-in-adapter routes a run event to the fragments of the page it changes
func (l *liveStream) runEvent(ctx context.Context, ev domain.RunUpdated) ([]fragment, error) {
	if l.s.cfg.Runs == nil {
		return nil, nil
	}
	switch l.view {
	case "commits", "summary":
		return refresh, nil // the checks of the commits, the recent actions
	case "actions":
		return refresh, nil // the rows, and a new run
	case "run":
		if strconv.FormatInt(ev.Run.ID, 10) != l.n {
			return nil, nil
		}
		return refresh, nil
	case "mr":
		ofHead := ev.Run.CheckSha() == l.head
		l.rememberRun(ev.Run.ID, ofHead)
		// A dependency run moves the Bernard row of the checks: the
		// record's own change goes to the owner topic only.
		if !ofHead && !ev.Run.IsDeps() {
			return nil, nil
		}
		return l.mrChecks(ctx)
	}
	return nil, nil
}

// rememberRun records whether a run is one of the head of the page.
func (l *liveStream) rememberRun(id int64, ofHead bool) {
	if l.headRuns == nil || len(l.headRuns) >= maxHeadRuns {
		l.headRuns = make(map[int64]bool)
	}
	l.headRuns[id] = ofHead
}

// jobOfHead tells whether the run of a job is one of the head of the page,
// reading the run the first time.
func (l *liveStream) jobOfHead(ctx context.Context, job domain.CIJob) (bool, error) {
	if ofHead, known := l.headRuns[job.RunID]; known {
		return ofHead, nil
	}
	run, err := l.s.cfg.Runs.GetRun(ctx, principal(ctx), job.Repo, job.RunID, 0)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	ofHead := run.Run.CheckSha() == l.head
	l.rememberRun(job.RunID, ofHead)
	return ofHead, nil
}

// mrChecks is the checks block of the merge request page, read again for the
// head the page shows: a run or a job of that head changed. A job event does
// not name its commit; reading the checks of the head is one store read, and
// a job of another commit leaves them as they were.
func (l *liveStream) mrChecks(ctx context.Context) ([]fragment, error) {
	if !isFullID(l.head) {
		return nil, nil
	}
	name, err := domain.ParseRepoName(l.repo)
	if err != nil {
		return nil, nil
	}
	repo, err := l.s.repoRecord(ctx, name)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return gap, nil
	case err != nil:
		return nil, err
	}
	checks := l.s.checksFor(ctx, name, l.head)
	n, _ := strconv.ParseInt(l.n, 10, 64)
	deps := l.s.depsCheck(ctx, name, n)
	f, err := renderFragment(ctx, "ci-run", MRChecks(checksSection(repo, checks, deps)))
	if err != nil {
		return nil, err
	}
	summary := checksSummary(name, l.head, checks)
	summary.Deps = deps
	sum, err := renderFragment(ctx, "ci-run", MRChecksSum(summary))
	if err != nil {
		return nil, err
	}
	// The merge form is the owner's: a visitor's stream never carries it.
	if !SignedIn(ctx) {
		return []fragment{f, sum}, nil
	}
	controls, err := renderFragment(ctx, "ci-run", MRMergeChecks(checksSummary(name, l.head, checks)))
	if err != nil {
		return nil, err
	}
	if controls.html == l.mergeChecksHTML {
		return []fragment{f, sum}, nil
	}
	l.mergeChecksHTML = controls.html
	return []fragment{f, sum, controls}, nil
}

// jobEvent updates the run page, the job page and the checks.
func (l *liveStream) jobEvent(ctx context.Context, ev domain.JobUpdated) ([]fragment, error) {
	if l.s.cfg.Runs == nil {
		return nil, nil
	}
	switch l.view {
	case "run":
		if strconv.FormatInt(ev.Job.RunID, 10) != l.n {
			return nil, nil
		}
		return refresh, nil
	case "job":
		if ev.Job.ID != l.job {
			return nil, nil
		}
		return refresh, nil // the state, the annotations, the rail
	case "mr":
		if !isFullID(l.head) {
			return nil, nil
		}
		ofHead, err := l.jobOfHead(ctx, ev.Job)
		if err != nil || !ofHead {
			return nil, err
		}
		return l.mrChecks(ctx)
	}
	return nil, nil
}
