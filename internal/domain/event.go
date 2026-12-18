// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"fmt"
	"regexp"
	"time"
)

// ZeroOID is the object ID that stands for "no object" in a ref update.
const ZeroOID = "0000000000000000000000000000000000000000"

// RefUpdate is one ref change of a push, as Git reports it to the hooks.
type RefUpdate struct {
	// Old is the previous object ID, ZeroOID when the ref is created.
	Old string
	// New is the new object ID, ZeroOID when the ref is deleted.
	New string
	// Ref is the full ref name, such as refs/heads/main.
	Ref string
}

var oidRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// maxRefLen bounds a ref name.
const maxRefLen = 4096

// NewRefUpdate validates the parts of a ref update as Git reports them: two
// 40-digit lowercase hexadecimal object IDs (sha1) and a non-empty ref name.
func NewRefUpdate(oldOID, newOID, ref string) (RefUpdate, error) {
	if !oidRE.MatchString(oldOID) || !oidRE.MatchString(newOID) {
		return RefUpdate{}, fmt.Errorf("invalid object id in the update of %q", ref)
	}
	if ref == "" || len(ref) > maxRefLen {
		return RefUpdate{}, fmt.Errorf("invalid ref name %q", ref)
	}
	return RefUpdate{Old: oldOID, New: newOID, Ref: ref}, nil
}

// IsCreate reports whether the update creates the ref.
func (u RefUpdate) IsCreate() bool { return u.Old == ZeroOID }

// IsDelete reports whether the update deletes the ref.
func (u RefUpdate) IsDelete() bool { return u.New == ZeroOID }

// Event is something that happened in the forge, published on the event bus.
type Event interface {
	// EventKind names the kind of event.
	EventKind() string
}

// RepoCreated is published when a repository comes into being.
type RepoCreated struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Visibility Visibility
	At         time.Time
}

// EventKind implements Event.
func (RepoCreated) EventKind() string { return "repo.created" }

// RepoUpdated is published when the metadata of a repository, or its default
// branch, changed. The new state is read from the repository.
//
// The visibility fields tell who could read the repository before and after
// the change, and CreatedAt tells which repository of that name it was (a
// name can be deleted and created again): the event stream decides who may be
// told from them.
type RepoUpdated struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	At     time.Time
	// Visibility is the visibility after the change, Previous the one before.
	Visibility, Previous Visibility
	// CreatedAt is the creation time of the repository.
	CreatedAt time.Time
}

// EventKind implements Event.
func (RepoUpdated) EventKind() string { return "repo.updated" }

// RepoDeleted is published after a repository was deleted. It records the
// visibility the repository had, which decides who may be told.
type RepoDeleted struct {
	RepoID     RepoID
	Repo       RepoName
	Visibility Visibility
	At         time.Time
	// CreatedAt is the creation time of the repository that was deleted.
	CreatedAt time.Time
}

// EventKind implements Event.
func (RepoDeleted) EventKind() string { return "repo.deleted" }

// PushEvent is published after a push has been accepted.
//
// It carries the visibility and the creation time of the repository as read
// when the push was recorded, so the event stream does not read them later,
// when the repository may have changed or been recreated. A zero CreatedAt
// means the repository was unknown: the event is not delivered.
type PushEvent struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID  RepoID
	Repo    RepoName
	Updates []RefUpdate
	At      time.Time
	// Visibility is the visibility of the repository at publish time.
	Visibility Visibility
	// CreatedAt is the creation time of the repository that was pushed to.
	CreatedAt time.Time
}

// EventKind implements Event.
func (PushEvent) EventKind() string { return "repo.pushed" }

// MergeRequestOpened is published when a merge request is opened.
type MergeRequestOpened struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	At           time.Time
	// Visibility and CreatedAt are those of the repository when the event
	// was published, like PushEvent's.
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (MergeRequestOpened) EventKind() string { return "mr.opened" }

// MergeRequestMerged is published when a merge request was merged, before the
// PushEvent of the target branch.
type MergeRequestMerged struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	At           time.Time
	Visibility   Visibility
	CreatedAt    time.Time
	// Auto says that auto-merge made the merge.
	Auto bool
}

// EventKind implements Event.
func (MergeRequestMerged) EventKind() string { return "mr.merged" }

// MergeRequestAutoMergeEnabled is published when auto-merge was enabled on a
// merge request.
type MergeRequestAutoMergeEnabled struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	At           time.Time
	Visibility   Visibility
	CreatedAt    time.Time
}

// EventKind implements Event.
func (MergeRequestAutoMergeEnabled) EventKind() string { return "mr.auto_merge_enabled" }

// MergeRequestAutoMergeCancelled is published when auto-merge was cancelled
// on a merge request, by hand or by the server.
type MergeRequestAutoMergeCancelled struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	// Reason says why, in words.
	Reason     string
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (MergeRequestAutoMergeCancelled) EventKind() string { return "mr.auto_merge_cancelled" }

// MergeRequestClosed is published when a merge request was closed without
// merging.
type MergeRequestClosed struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	At           time.Time
	Visibility   Visibility
	CreatedAt    time.Time
}

// EventKind implements Event.
func (MergeRequestClosed) EventKind() string { return "mr.closed" }

// MergeRequestReady is published when a draft merge request was marked ready
// for review: its title lost the draft prefix.
type MergeRequestReady struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	MergeRequest MergeRequest
	At           time.Time
	Visibility   Visibility
	CreatedAt    time.Time
}

// EventKind implements Event.
func (MergeRequestReady) EventKind() string { return "mr.ready" }

// CommentAdded is published when a comment was added to a merge request.
type CommentAdded struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Number     int64
	Comment    Comment
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (CommentAdded) EventKind() string { return "mr.comment_added" }

// IssueOpened is published when an issue is opened.
type IssueOpened struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Issue  Issue
	At     time.Time
	// Visibility and CreatedAt are those of the repository when the event
	// was published, like PushEvent's.
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (IssueOpened) EventKind() string { return "issue.opened" }

// IssueReferenced refreshes an issue's merge request back-references.
type IssueReferenced struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID              RepoID
	Repo                RepoName
	Issue, MergeRequest int64
	At                  time.Time
	Visibility          Visibility
	CreatedAt           time.Time
}

// EventKind implements Event.
func (IssueReferenced) EventKind() string { return "issue.referenced" }

// IssueClosed is published when an issue was closed.
type IssueClosed struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Issue      Issue
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (IssueClosed) EventKind() string { return "issue.closed" }

// IssueResolved is published when an issue was resolved.
type IssueResolved struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Issue      Issue
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (IssueResolved) EventKind() string { return "issue.resolved" }

// IssueReopened is published when a closed issue was reopened.
type IssueReopened struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Issue      Issue
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (IssueReopened) EventKind() string { return "issue.reopened" }

// IssueCommented is published when a comment was added to an issue.
type IssueCommented struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Number     int64
	Comment    IssueComment
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (IssueCommented) EventKind() string { return "issue.commented" }

// IssueSubmitted is published when an anonymous submission awaits moderation.
// It carries no content, and is delivered to the owner topic only: never to
// home or to a repository topic.
type IssueSubmitted struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	ID     PendingIssueID
	At     time.Time
}

// EventKind implements Event.
func (IssueSubmitted) EventKind() string { return "issue.submitted" }

// IssuePendingRemoved is published when a pending submission is rejected, so
// the other open inboxes drop it. Like IssueSubmitted it carries no content
// and is delivered to the owner topic only.
type IssuePendingRemoved struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	ID     PendingIssueID
	At     time.Time
}

// EventKind implements Event.
func (IssuePendingRemoved) EventKind() string { return "issue.pending_removed" }

// DependencyUpdatesFound is published when a dependency check finds updates
// absent from the previous check. Count is the number of new ones. It carries
// no version details and is delivered to the owner topic only.
type DependencyUpdatesFound struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	Count  int
	At     time.Time
}

// EventKind implements Event.
func (DependencyUpdatesFound) EventKind() string { return "deps.updates_found" }

// DependencyUpdatesChanged is published after a Bernard record changed in any
// way the owner sees: updates, state, merge request, ignore or snooze. It
// carries no details, goes to the owner topic of the internal bus only and has
// no API representation: it is a signal for the web live view to refresh.
type DependencyUpdatesChanged struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	At     time.Time
}

// EventKind implements Event.
func (DependencyUpdatesChanged) EventKind() string { return "deps.changed" }

// JournalUpdated is published after a push wrote to the activity journal (a
// tag, or commits on the default branch). Like DependencyUpdatesChanged it
// carries no details and goes to the owner topic only: a signal for the inbox
// to refresh. The other entries come with events the inbox follows already.
type JournalUpdated struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID RepoID
	Repo   RepoName
	At     time.Time
}

// EventKind implements Event.
func (JournalUpdated) EventKind() string { return "journal.updated" }

// CommentEdited is published when the text of a note was edited.
type CommentEdited struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Number     int64
	Comment    Comment
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (CommentEdited) EventKind() string { return "mr.comment_edited" }

// CommentDeleted is published when the text of a note was deleted.
type CommentDeleted struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Number     int64
	Comment    Comment
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (CommentDeleted) EventKind() string { return "mr.comment_deleted" }

// CommentResolved is published when a thread was resolved or reopened.
type CommentResolved struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	Number     int64
	Comment    Comment
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (CommentResolved) EventKind() string { return "mr.comment_resolved" }

// MergeRequestMergeability is published when the mergeability of an open merge
// request changed.
type MergeRequestMergeability struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID       RepoID
	Repo         RepoName
	Number       int64
	Mergeability Mergeability
	At           time.Time
	Visibility   Visibility
	CreatedAt    time.Time
}

// EventKind implements Event.
func (MergeRequestMergeability) EventKind() string { return "mr.mergeability" }

// EventGap tells a subscriber that it missed events because it was too slow;
// it must refresh its whole view.
type EventGap struct{}

// EventKind implements Event.
func (EventGap) EventKind() string { return "gap" }

// MirrorFailed is published when a mirror enters failing or paused (transitions only).
type MirrorFailed struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	State      MirrorState
	Class      MirrorFailureClass
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

func (MirrorFailed) EventKind() string { return "mirror.failed" }

// MirrorRecovered is published when a failing or paused mirror succeeds again.
type MirrorRecovered struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Repo       RepoName
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

func (MirrorRecovered) EventKind() string { return "mirror.recovered" }

// ReleasePublished records a release lifecycle change.
type ReleasePublished struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Release    Release
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (ReleasePublished) EventKind() string { return "release.published" }

// ReleaseUpdated records a release lifecycle change.
type ReleaseUpdated struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Release    Release
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (ReleaseUpdated) EventKind() string { return "release.updated" }

// ReleaseDeleted records a release lifecycle change.
type ReleaseDeleted struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Release    Release
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (ReleaseDeleted) EventKind() string { return "release.deleted" }

// ReleaseUnpublished records a release lifecycle change.
type ReleaseUnpublished struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID     RepoID
	Release    Release
	At         time.Time
	Visibility Visibility
	CreatedAt  time.Time
}

// EventKind implements Event.
func (ReleaseUnpublished) EventKind() string { return "release.unpublished" }

// IssueEdited reports changed text fields.
type IssueEdited struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID        RepoID
	Issue         Issue
	ChangedFields []string
	At            time.Time
	Visibility    Visibility
	CreatedAt     time.Time
}

func (IssueEdited) EventKind() string { return "issue.edited" }

// MergeRequestEdited reports changed text fields.
type MergeRequestEdited struct {
	// RepoID is the ID of the repository; empty where the publisher does not set it yet.
	RepoID        RepoID
	MergeRequest  MergeRequest
	ChangedFields []string
	At            time.Time
	Visibility    Visibility
	CreatedAt     time.Time
}

func (MergeRequestEdited) EventKind() string { return "mr.edited" }
