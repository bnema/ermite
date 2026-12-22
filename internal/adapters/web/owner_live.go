package web

import (
	"context"
	"net/url"

	"bnema.dev/ermite/internal/domain"
)

// ownerEvent is the name of the live event that carries the owner
// navigation to the home page.
const ownerEvent = "owner"

// ownerStreamOK tells whether the request may follow the owner topic: the
// signed-in owner, with one of the owner views the server has.
func (s *Server) ownerStreamOK(ctx context.Context, q url.Values) bool {
	if s.cfg.Inbox == nil || !SignedIn(ctx) {
		return false
	}
	switch q.Get("view") {
	case "inbox", "work", "activity":
		return true
	case "deps":
		return s.cfg.Deps != nil
	case "insights":
		_, ok := s.cfg.Traffic.(TrafficForgeReader)
		return ok
	}
	return false
}

// ownerViewEvent reports whether the event changes what view displays, the
// navigation aside.
func ownerViewEvent(view string, ev domain.Event) bool {
	switch ev.(type) {
	case domain.RepoDeleted, domain.RepoRenamed:
		return true // every view names repositories
	case domain.RepoUpdated:
		return view != "insights"
	}
	switch view {
	case "inbox":
		switch ev.(type) {
		case domain.IssueSubmitted, domain.IssuePendingRemoved,
			domain.JournalUpdated, domain.DependencyUpdatesFound, domain.DependencyUpdatesChanged, domain.ReleasePublished:
			return true
		case domain.RunUpdated:
			return navCountEvent(ev)
		}
		return mrRowEvent(ev) // the order and the time of the ready rows
	case "work":
		switch ev.(type) {
		case domain.IssueEdited, domain.IssueOpened, domain.IssueResolved, domain.IssueClosed, domain.IssueReopened, domain.IssueCommented, domain.RunUpdated:
			return true
		}
		return mrRowEvent(ev)
	case "activity":
		switch ev.(type) {
		case domain.RunUpdated, domain.JournalUpdated, domain.ReleasePublished,
			// The journal records these without a JournalUpdated of their own.
			domain.MergeRequestOpened, domain.MergeRequestMerged, domain.MergeRequestClosed,
			domain.IssueOpened, domain.IssueClosed, domain.IssueResolved:
			return true
		}
	case "deps":
		switch ev.(type) {
		case domain.DependencyUpdatesFound, domain.DependencyUpdatesChanged, domain.RunUpdated:
			return true
		}
	}
	return false
}

// mrRowEvent reports whether the event changes the row of a merge request: its
// state, its title, or the time it was last updated, which also orders it.
func mrRowEvent(ev domain.Event) bool {
	switch ev.(type) {
	case domain.MergeRequestOpened, domain.MergeRequestEdited, domain.MergeRequestMerged, domain.MergeRequestClosed, domain.MergeRequestReady,
		domain.MergeRequestAutoMergeEnabled, domain.MergeRequestAutoMergeCancelled,
		domain.CommentAdded, domain.CommentEdited, domain.CommentDeleted, domain.CommentResolved:
		return true
	}
	return false
}

// navCountEvent reports whether the event can change the counts of the owner
// navigation. A run counts only when it is queued or completes.
func navCountEvent(ev domain.Event) bool {
	switch e := ev.(type) {
	case domain.IssueSubmitted, domain.IssuePendingRemoved, domain.IssueOpened, domain.IssueClosed, domain.IssueReopened, domain.IssueResolved,
		domain.MergeRequestOpened, domain.MergeRequestEdited, domain.MergeRequestMerged, domain.MergeRequestClosed, domain.MergeRequestReady,
		domain.JournalUpdated, domain.DependencyUpdatesFound, domain.DependencyUpdatesChanged, domain.ReleasePublished,
		domain.RepoUpdated, domain.RepoDeleted:
		return true
	case domain.RunUpdated:
		return e.Run.Status == domain.CIQueued || e.Run.Status == domain.CICompleted
	}
	return false
}

// owner asks an owner page to read itself again when the event changes what it
// displays or the counts of its navigation. It reads nothing.
func (l *liveStream) owner(ctx context.Context, ev domain.Event) []fragment {
	if l.s.cfg.Inbox == nil || !SignedIn(ctx) {
		return nil
	}
	if ownerViewEvent(l.view, ev) || navCountEvent(ev) {
		return refresh
	}
	return nil
}

// ownerNavFragment is the owner navigation, with current shown, when the
// event can change its counts; nothing otherwise or for anyone but the owner.
func (l *liveStream) ownerNavFragment(ctx context.Context, ev domain.Event, current string) ([]fragment, error) {
	if !navCountEvent(ev) {
		return nil, nil
	}
	n := l.s.ownerNav(ctx, current)
	if n == nil {
		return nil, nil
	}
	f, err := renderFragment(ctx, ownerEvent, OwnerNavBar(*n))
	if err != nil {
		return nil, err
	}
	return []fragment{f}, nil
}
