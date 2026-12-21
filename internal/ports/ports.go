// SPDX-License-Identifier: AGPL-3.0-or-later

// Package ports declares every interface that crosses a layer, and the
// parameter and result types of the use case interfaces.
//
// Outbound ports (ports.go) are what the use cases need from the outside
// world: adapters implement them. Inbound ports (services.go) are the use
// cases as the adapters that serve requests see them: the types of package usecase
// implement them. Adapters and use cases depend on this package and on domain,
// never on each other; internal/app wires the implementations. All the mocks are generated in
// ports/mocks.
package ports

import (
	"context"
	"fmt"
	"io"
	"time"

	"bnema.dev/ermite/internal/domain"
)

//go:generate go tool mockery

// RepoMetaStore keeps repository metadata. It is the source of truth for
// everything ermite owns about a repository except its Git data.
type RepoMetaStore interface {
	// Create stores repo with its assigned ID. It returns domain.ErrAlreadyExists if a repository
	// with that name exists, including when a concurrent Create wins. A former
	// name of another repository is free, but its redirect stays until
	// ClaimName: a creation rolled back before then keeps the redirect.
	Create(ctx context.Context, repo domain.Repo) error
	// ClaimName removes the redirect held by the current name of the
	// repository of ID id, once its creation is complete. It returns
	// domain.ErrNotFound when the repository is gone or being deleted.
	ClaimName(ctx context.Context, id domain.RepoID) error
	// CreateOnPush never reclaims a former name, even across concurrent renames.
	CreateOnPush(ctx context.Context, repo domain.Repo) error
	// Get returns the repository, or domain.ErrNotFound.
	Get(ctx context.Context, name domain.RepoName) (domain.Repo, error)
	// GetByID returns the repository of ID id under its current name, or
	// domain.ErrNotFound when no repository has that ID: unknown, deleted
	// (even when another repository took its name), or being deleted.
	GetByID(ctx context.Context, id domain.RepoID) (domain.Repo, error)
	// List returns every repository ordered by name.
	List(ctx context.Context) ([]domain.Repo, error)
	// Rename gives the repository of ID id, currently named oldName, the name
	// newName and records oldName as a former name that leads to it
	// (LookupFormerName). The keys of the repository are named by its ID, so
	// nothing else moves. The same name returns the repository unchanged. It
	// returns domain.ErrAlreadyExists when another repository has newName,
	// domain.ErrNotFound when no repository has the ID under oldName or it is
	// being deleted, and domain.ErrConflict when concurrent writes keep it from
	// committing.
	Rename(ctx context.Context, id domain.RepoID, oldName, newName domain.RepoName) (domain.Repo, error)
	// LookupFormerName returns the ID of the repository that had the name
	// name before a rename, or domain.ErrNotFound when name is no former name
	// of a live repository: never one, taken again by a repository, or its
	// repository is deleted or being deleted. A repository keeps a bounded
	// number of former names, the most recent ones.
	LookupFormerName(ctx context.Context, name domain.RepoName) (domain.RepoID, error)
	// MutateForRepo applies fn to the stored repository of ID id, found by
	// that ID (name only names it in errors: a repository renamed since the
	// caller read it is still mutated), and writes under the version read.
	// Concurrent writes retry fn up to a bounded number of attempts, then
	// return domain.ErrConflict. fn must be pure and safe to call several
	// times, and must not change Name or ID. changed=false writes nothing. It
	// returns the stored repository, or domain.ErrNotFound when no repository
	// has the ID (missing, being deleted, or deleted, even when created again
	// under the name), on any attempt. Errors from fn are returned unchanged
	// with nothing written.
	MutateForRepo(ctx context.Context, name domain.RepoName, id domain.RepoID, fn func(*domain.Repo) (changed bool, err error)) (domain.Repo, error)
	// Delete removes the repository of ID id, found by that ID under its
	// current name (name is the one the caller knows), and everything keyed
	// to it: its merge requests, their comments and read positions, and its
	// number sequence. A repository created again under the same name starts
	// empty, with its numbers starting at 1. Its former names lead nowhere
	// once it is deleted. Deleting a missing one is not an
	// error. When no repository has the ID and name names one of another ID,
	// it is domain.ErrNotFound and removes nothing.
	Delete(ctx context.Context, name domain.RepoName, id domain.RepoID) error
}

// StagedID identifies a repository being created. It is opaque to callers.
type StagedID string

// RepoDirs is the result of listing the repository directories.
type RepoDirs struct {
	// IDs are the repositories of the directories named after a valid
	// repository ID.
	IDs []domain.RepoID
	// Invalid are the entries that cannot be a repository directory.
	Invalid []string
}

// GitRepos manages bare repository directories.
type GitRepos interface {
	// Stage creates an empty bare repository outside the public directory
	// and returns its identifier.
	Stage(ctx context.Context) (StagedID, error)
	// Publish moves a staged repository to the final place of the repository
	// repo. It returns domain.ErrAlreadyExists if a directory for it exists;
	// the staged repository is left in place for Discard.
	Publish(ctx context.Context, id StagedID, repo domain.RepoID) error
	// Discard removes a staged repository. A missing one is not an error.
	Discard(ctx context.Context, id StagedID) error
	// PurgeStaging removes every staged repository left by a previous run.
	PurgeStaging(ctx context.Context) error
	// List returns the repository directories.
	List(ctx context.Context) (RepoDirs, error)
	// Trash moves the repository directory to the trash, where it can be
	// recovered by hand. It returns domain.ErrNotFound if there is none.
	Trash(ctx context.Context, repo domain.RepoID) error
	// DefaultBranch returns the branch HEAD points to (without refs/heads/)
	// and whether that branch exists. It returns domain.ErrNotFound if there
	// is no such repository.
	DefaultBranch(ctx context.Context, repo domain.RepoID) (branch string, exists bool, err error)
	// HasBranch reports whether refs/heads/<branch> exists. A name that
	// cannot be a branch does not exist. It returns domain.ErrNotFound if
	// there is no such repository.
	HasBranch(ctx context.Context, repo domain.RepoID, branch string) (bool, error)
	// HeadBranch returns the short name of the branch HEAD points to, whether
	// or not that branch exists, and "" when HEAD is detached. It reads no
	// refs, so it is cheap enough for a listing. It returns
	// domain.ErrNotFound if there is no such repository.
	HeadBranch(ctx context.Context, repo domain.RepoID) (string, error)
	// SetDefaultBranch points HEAD to the branch, which need not exist yet.
	SetDefaultBranch(ctx context.Context, repo domain.RepoID, branch string) error
	// Maintain refreshes the commit-graph of the repository.
	Maintain(ctx context.Context, repo domain.RepoID) error
	// MoveNamedDir moves the directory of the repository named name, from
	// before directories were named by ID, to the directory of repo. It
	// reports whether it moved one: nothing moves when only the directory of
	// repo exists, or neither. When both exist, or when the old entry is not
	// a directory, it moves nothing and returns an error naming the paths.
	// moved with an error means the directory moved but the move may not
	// survive a crash.
	MoveNamedDir(ctx context.Context, name domain.RepoName, repo domain.RepoID) (moved bool, err error)
}

// RepoFreshener is implemented by a RepoReader that keeps repositories open
// between reads. The use cases that write to a repository (a push, the
// maintenance that follows it) call Refresh so that the reader picks the change
// up at once instead of when its own timer says so. It is optional: reads
// stay correct without it.
type RepoFreshener interface {
	// Refresh tells the reader that the repository changed on disk. It does
	// not fail: a reader that cannot refresh finds out on its next read.
	Refresh(ctx context.Context, repo domain.RepoID)
}

// CommitQuery selects a page of history.
type CommitQuery struct {
	// Revision is where the history starts; the zero value is HEAD.
	Revision domain.Revision
	// Path restricts the history to the commits that changed this file or
	// directory; the root means the whole history.
	Path domain.TreePath
	// Skip is the number of commits of the listing to leave out. A caller that
	// pages passes the commit it got in CommitPage.Head as Revision and the
	// number of commits already read, so that every page walks the same
	// history even when the revision moves.
	Skip int
	// Limit is the number of commits wanted, 1 to MaxCommitLimit.
	Limit int
}

// MaxCommitTimes bounds RepoReader.CommitTimes.
const MaxCommitTimes = 100_000

// MaxCommitLimit is the most commits one CommitQuery may ask for.
const MaxCommitLimit = 1000

// Validate checks the page size and the offset of the query. It returns an
// error matching domain.ErrInvalidPageSize.
func (q CommitQuery) Validate() error {
	if q.Limit < 1 || q.Limit > MaxCommitLimit || q.Skip < 0 {
		return fmt.Errorf("list commits: %w: limit %d, skip %d", domain.ErrInvalidPageSize, q.Limit, q.Skip)
	}
	return nil
}

// CommitPage is a page of history, newest first.
type CommitPage struct {
	// Head is the commit the revision resolved to.
	Head domain.ObjectID
	// Commits has at most Limit commits.
	Commits []domain.Commit
	// HasMore tells that commits follow the last one.
	HasMore bool
}

// RepoReader reads the Git data of repositories, each named by its ID: refs,
// trees, blobs, history and diffs. An unknown ID, or a repository that has no
// directory, gives domain.ErrNotFound; so do an unknown revision, an empty
// repository (which has no commit) and a path that does not exist at the
// revision.
type RepoReader interface {
	// ListRefs returns HEAD, then the branches, then the tags, the last two
	// ordered by name. HEAD is always listed: when its branch does not exist
	// yet its ShortName and ids are empty.
	ListRefs(ctx context.Context, repo domain.RepoID) ([]domain.Ref, error)
	// ResolveRevision turns a revision into the commit it designates. A name
	// that is both a branch and a tag means the branch.
	ResolveRevision(ctx context.Context, repo domain.RepoID, rev domain.Revision) (domain.ResolvedRevision, error)
	// ResolveRefPath splits a path such as "feature/x/dir/file" into the
	// longest leading part that names a branch or a tag and the rest. When no
	// ref matches, the first segment may be a commit id (full, or abbreviated
	// to MinAbbrevLen or more). It returns domain.ErrNotFound if nothing
	// matches.
	ResolveRefPath(ctx context.Context, repo domain.RepoID, path string) (domain.RefPath, error)
	// GetTree lists the directory at path, at most domain.MaxTreeEntries
	// entries (Tree.Truncated tells). With includeLastCommit, the first
	// domain.MaxLastCommitEntries entries get their last commit. It returns
	// domain.ErrNotDirectory if path names something else.
	GetTree(ctx context.Context, repo domain.RepoID, rev domain.Revision, path domain.TreePath, includeLastCommit bool) (domain.Tree, error)
	// ListPaths lists the file and symlink paths of rev recursively in tree
	// order, at most maxPaths paths and maxBytes bytes of paths (PathList.Truncated
	// tells), skipping submodules and paths that are not addressable
	// (domain.IsAddressablePath).
	ListPaths(ctx context.Context, repo domain.RepoID, rev domain.Revision, maxPaths, maxBytes int) (domain.PathList, error)
	// OpenBlob returns the description of the file at path and a reader of its
	// content, which streams without holding the whole file in memory. The
	// caller must close the reader. It returns domain.ErrNotFile if path names
	// something else.
	OpenBlob(ctx context.Context, repo domain.RepoID, rev domain.Revision, path domain.TreePath) (domain.BlobInfo, io.ReadCloser, error)
	// ListCommits returns a page of history.
	ListCommits(ctx context.Context, repo domain.RepoID, q CommitQuery) (CommitPage, error)
	// GetCommit returns a commit with its statistics and its diff against the
	// first parent, bounded by limits.
	GetCommit(ctx context.Context, repo domain.RepoID, rev domain.Revision, limits domain.DiffLimits) (domain.CommitDetail, error)
	// CountCommits counts the commits reachable from head.
	CountCommits(ctx context.Context, repo domain.RepoID, head domain.ObjectID) (int, error)
	// CommitTimes are the committer dates of the commits reachable from head
	// committed at or after since, in no particular order; at most
	// MaxCommitTimes, truncated tells there were more.
	CommitTimes(ctx context.Context, repo domain.RepoID, head domain.ObjectID, since time.Time) (times []time.Time, truncated bool, err error)
	// LatestTag is the most recently created tag (the commit date for a
	// lightweight tag); ok is false when the repository has no tag.
	LatestTag(ctx context.Context, repo domain.RepoID) (tag domain.TagInfo, ok bool, err error)
	// TagDistance walks back from head, newest first, until a commit that a
	// tag (refs/tags/*, peeled) points to, counting at most limit commits
	// before it. ok is false when no tag of the repository leads to a commit.
	// A missing head is domain.ErrNotFound.
	TagDistance(ctx context.Context, repo domain.RepoID, head domain.ObjectID, limit int) (d domain.TagDistance, ok bool, err error)
}

// HTTPBackend tells how to run `git http-backend` for one request.
type HTTPBackend struct {
	// Path is the git-http-backend executable.
	Path string
	// Dir is the working directory of the process.
	Dir string
	// Env is the complete environment of the process: the isolated Git
	// environment, GIT_PROJECT_ROOT and the Git configuration of the request
	// (GIT_CONFIG_COUNT/KEY/VALUE). The caller may append to it.
	Env []string
	// RepoPath is the directory of the repository relative to
	// GIT_PROJECT_ROOT, slash-separated: the request path given to the
	// backend is "/" + RepoPath + "/" + the Git service path.
	RepoPath string
}

// GitBackend provides the Git side of smart HTTP.
type GitBackend interface {
	// HTTPBackend returns how to run git http-backend for the repository of
	// ID repo. For a push it also enables http.receivepack and sets
	// REMOTE_USER; a read request cannot reach receive-pack. It returns
	// domain.ErrNotFound when the ID is unknown or its directory is missing.
	HTTPBackend(ctx context.Context, repo domain.RepoID, push bool) (HTTPBackend, error)
}

// GitArchive writes the archive of a commit.
type GitArchive interface {
	// Archive writes the tree of the commit as a gzip-compressed tar to w, all
	// the paths below the directory prefix. It writes nothing and returns
	// domain.ErrNotFound when the repository or the commit does not exist.
	Archive(ctx context.Context, repo domain.RepoID, commit domain.ObjectID, prefix string, w io.Writer) error
}

// TokenStore keeps the stored tokens and the index from secret hash to token.
// The secret itself is never stored.
type TokenStore interface {
	// Create stores the token and its hash index in one write. It returns
	// domain.ErrAlreadyExists if the id or the hash is taken.
	Create(ctx context.Context, token domain.Token) error
	// Get returns the token with that id, or domain.ErrNotFound.
	Get(ctx context.Context, id string) (domain.Token, error)
	// FindByHash returns the token whose secret has that hash, or
	// domain.ErrNotFound.
	FindByHash(ctx context.Context, hash domain.TokenHash) (domain.Token, error)
	// List returns every token, oldest first.
	List(ctx context.Context) ([]domain.Token, error)
	// Revoke removes the token and its hash index in one write, or returns
	// domain.ErrNotFound.
	Revoke(ctx context.Context, id string) error
	// Touch records that the token was used at the given time. It returns
	// domain.ErrNotFound if the token is gone.
	Touch(ctx context.Context, id string, at time.Time) error
}

// IssueStore keeps the issues of the repositories and their comments. Issues
// share the number sequence of the merge requests of their repository, so that
// "#n" names one record. Create and SaveComment return domain.ErrNotFound when
// the repository does not exist, so that deleting a repository leaves nothing
// for one created again under its name. The reads take the ID of the
// repository and are domain.ErrNotFound when no repository has it (unknown,
// deleted, being deleted); the records they return carry the current name of
// the repository. *kvstore.Issues implements it.
type IssueStore interface {
	// CountOpen returns the number of open issues from the repository index.
	CountOpen(ctx context.Context, id domain.RepoID) (int, error)
	// Create stores the issue under the next number of its repository (the
	// one merge requests draw from), which it sets, and returns it. A number
	// is never given twice, to an issue or to a merge request, even by a
	// concurrent Create. repoID is the repository the write was authorized
	// on: domain.ErrNotFound when issue.Repo names another one.
	Create(ctx context.Context, repoID domain.RepoID, issue domain.Issue) (domain.Issue, error)
	// Get returns the issue, or domain.ErrNotFound. Its Version tells Update
	// which state it was read at.
	Get(ctx context.Context, id domain.RepoID, number int64) (domain.Issue, error)
	// List returns a page of the issues of the repository in the given state
	// (any when empty), highest number first.
	List(ctx context.Context, id domain.RepoID, params ListIssuesParams) (IssuePage, error)
	// ListOpenAll returns the open issues of every repository, reading only
	// the open ones (through the same index). The order is unspecified.
	ListOpenAll(ctx context.Context) ([]domain.Issue, error)
	// Update replaces the stored issue and keeps the index of the open issues
	// in step. It returns domain.ErrNotFound if there is none and
	// domain.ErrConflict if another write changed it since issue was read.
	// Events are appended atomically with the write, with sequence IDs assigned
	// by the store. Events beyond kvstore.MaxIssueEvents (500) are silently dropped.
	// repoID is the repository the write was authorized on: domain.ErrNotFound
	// when issue.Repo names another one.
	Update(ctx context.Context, repoID domain.RepoID, issue domain.Issue, events ...domain.IssueEvent) error
	// ListEvents returns history oldest first.
	ListEvents(ctx context.Context, id domain.RepoID, number int64) ([]domain.IssueEvent, error)
	// SaveComment writes a comment and the issue it belongs to in one batch: a
	// new comment (Version 0) must not exist yet, an existing one must be
	// unchanged since it was read, and so must issue. It returns
	// domain.ErrConflict otherwise. The caller sets issue.CommentSeq, the
	// comment's ID for a new comment, and issue.UpdatedAt. It returns
	// domain.ErrNotFound when issue.Repo does not name the repository of
	// repoID.
	SaveComment(ctx context.Context, repoID domain.RepoID, issue domain.Issue, c domain.IssueComment) error
	// ListComments returns the comments of the issue, oldest first.
	ListComments(ctx context.Context, id domain.RepoID, number int64) ([]domain.IssueComment, error)
}

// PendingIssueStore keeps the issues submitted through the public form until
// the owner decides. They have no number: Approve gives one. Put and Approve
// return domain.ErrNotFound when the repository does not exist, so that
// deleting a repository leaves nothing for one created again under its name.
// *kvstore.PendingIssues implements it.
type PendingIssueStore interface {
	// Put stores the pending issue; its id must be new. repoID is the
	// repository the submission was accepted for: domain.ErrNotFound when
	// p.Repo names another one.
	Put(ctx context.Context, repoID domain.RepoID, p domain.PendingIssue) error
	// Get returns the pending issue of the repository of ID repoID, or
	// domain.ErrNotFound (also when no repository has that ID).
	Get(ctx context.Context, repoID domain.RepoID, id domain.PendingIssueID) (domain.PendingIssue, error)
	// List returns a page of the pending issues of the repository of ID
	// repoID, or of every repository when repoID is empty, oldest first. A
	// PageSize of 0 means every one. An ID no repository has is
	// domain.ErrNotFound.
	List(ctx context.Context, repoID domain.RepoID, page ListPendingParams) (PendingIssuePage, error)
	// Count returns how many pending issues there are in all repositories,
	// reading at most domain.MaxPendingIssues+1 of them.
	Count(ctx context.Context) (int, error)
	// Approve takes the next number of the repository (the one merge requests
	// and issues share), writes the issue domain.ApprovedIssue(pending, now)
	// with that number, indexes it as open and deletes the pending record,
	// in one batch. It returns domain.ErrNotFound when either is missing, or
	// when repo no longer names the repository of repoID.
	Approve(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, id domain.PendingIssueID, now time.Time) (domain.Issue, error)
	// Delete removes the pending issue, or returns domain.ErrNotFound, also
	// when repo no longer names the repository of repoID.
	Delete(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, id domain.PendingIssueID) error
}

// IssueKeyStore keeps the server key of the public issue form, from which the
// use cases derive their subkeys.
type IssueKeyStore interface {
	// Key returns the 32-byte secret. The first call on an empty store
	// generates and stores it; a restart keeps it.
	Key(ctx context.Context) ([]byte, error)
}

// IssueBanStore keeps the bans of submitters, by the hash of their client key.
type IssueBanStore interface {
	// Ban bans the hash until the given time, replacing an earlier ban.
	Ban(ctx context.Context, hash []byte, until time.Time) error
	// Banned reports whether the hash is banned at now. An expired ban counts
	// as not banned and is deleted.
	Banned(ctx context.Context, hash []byte, now time.Time) (bool, error)
}

// MergeRequestStore keeps the merge requests of the repositories, their
// comments and the read position of the reviewer. A repository has no entry
// until its first merge request. Create, SaveComment and SetRead return
// domain.ErrNotFound when the repository does not exist, so that deleting a
// repository leaves nothing for one created again under its name. The reads
// take the ID of the repository and are domain.ErrNotFound when no repository
// has it (unknown, deleted, being deleted); the records they return carry the
// current name of the repository.
type MergeRequestStore interface {
	// Create stores the merge request under the next number of its
	// repository, which it sets, and returns it. Numbers start at 1 and are
	// never reused, even by a concurrent Create. repoID is the repository the
	// write was authorized on: domain.ErrNotFound when mr.Repo names another
	// one.
	Create(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest) (domain.MergeRequest, error)
	// Get returns the merge request, or domain.ErrNotFound. Its Version
	// tells Update which state it was read at.
	Get(ctx context.Context, id domain.RepoID, number int64) (domain.MergeRequest, error)
	// List returns every merge request of the repository, highest number
	// first.
	List(ctx context.Context, id domain.RepoID) ([]domain.MergeRequest, error)
	// ListOpen returns the open merge requests of the repository, highest
	// number first, reading only the open ones (through an index).
	ListOpen(ctx context.Context, id domain.RepoID) ([]domain.MergeRequest, error)
	// ListOpenAll returns the open merge requests of every repository,
	// reading only the open ones (through the same index). The order is
	// unspecified.
	ListOpenAll(ctx context.Context) ([]domain.MergeRequest, error)
	// CountOpen returns the number of open merge requests of the repository
	// from the index of keys: no request is read.
	CountOpen(ctx context.Context, id domain.RepoID) (int, error)
	// OpenBySource returns the numbers of the open merge requests whose source
	// branch is one of branches (short names), from an index of keys: a push
	// looks up the branches it moved, whatever the number of merge requests the
	// repository ever had. No request is read. It stops after limit numbers (a
	// limit of 0 or less means none) and reports truncated when there are more,
	// without counting them; the context is checked between keys, and a
	// cancelled one ends the lookup with its error and what was found so far.
	OpenBySource(ctx context.Context, id domain.RepoID, branches []string, limit int) (numbers []int64, truncated bool, err error)
	// OpenByTarget is OpenBySource for the open merge requests whose target
	// branch is one of branches.
	OpenByTarget(ctx context.Context, id domain.RepoID, branches []string, limit int) (numbers []int64, truncated bool, err error)
	// Update replaces the stored merge request. It returns domain.ErrNotFound
	// if there is none, or when mr.Repo does not name the repository of
	// repoID, and domain.ErrConflict if another write changed it since mr was
	// read.
	Update(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest) error
	// ListComments returns the comments of the merge request, oldest first.
	ListComments(ctx context.Context, id domain.RepoID, number int64) ([]domain.Comment, error)
	// GetComment returns one comment, or domain.ErrNotFound.
	GetComment(ctx context.Context, repoID domain.RepoID, number int64, id int64) (domain.Comment, error)
	// SaveComment writes a comment and the merge request it belongs to in one
	// batch: a new comment (Version 0) must not exist yet, an existing one
	// must be unchanged since it was read, and so must mr. It returns
	// domain.ErrConflict otherwise. The caller sets mr.CommentSeq and the
	// comment's ID for a new comment, and mr.UpdatedAt. It returns
	// domain.ErrNotFound when mr.Repo does not name the repository of repoID.
	SaveComment(ctx context.Context, repoID domain.RepoID, mr domain.MergeRequest, c domain.Comment) error
	// GetRead returns the head the reviewer last marked read, or the zero
	// ObjectID when there is none.
	GetRead(ctx context.Context, id domain.RepoID, number int64) (domain.ObjectID, error)
	// SetRead records the head the reviewer has read. It returns
	// domain.ErrNotFound when repo does not name the repository of repoID,
	// and domain.ErrConflict when concurrent writes to the repository keep it
	// from landing.
	SetRead(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, number int64, head domain.ObjectID) error
	// GetMergeability returns the stored mergeability of an open merge request,
	// or domain.ErrNotFound when there is none.
	GetMergeability(ctx context.Context, id domain.RepoID, number int64) (domain.Mergeability, error)
	// PutMergeability stores the mergeability. A Version of 0 requires that
	// none is stored, otherwise the stored one must be unchanged since it was
	// read (domain.ErrConflict). It returns domain.ErrNotFound when the merge
	// request is not stored or not open, so that a late write never resurrects
	// a record, and when m.Repo does not name the repository of repoID.
	PutMergeability(ctx context.Context, repoID domain.RepoID, m domain.Mergeability) error
	// DeleteMergeability removes the stored mergeability; no error when
	// absent. It returns domain.ErrNotFound when repo does not name the
	// repository of repoID.
	DeleteMergeability(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, number int64) error
}

// MergeGit is what merge requests need from the Git repositories beyond
// RepoReader. Every method takes the ID of the repository and returns
// domain.ErrNotFound when the ID is unknown or the repository has no
// directory.
type MergeGit interface {
	// BranchHead returns the commit refs/heads/<branch> points to, or
	// domain.ErrNotFound when there is no such branch.
	BranchHead(ctx context.Context, repo domain.RepoID, branch string) (domain.ObjectID, error)
	// HasCommit reports whether the repository holds that commit.
	HasCommit(ctx context.Context, repo domain.RepoID, id domain.ObjectID) (bool, error)
	// MergeBase returns the best common ancestor of two commits, or
	// domain.ErrNotFound when they share no history.
	MergeBase(ctx context.Context, repo domain.RepoID, a, b domain.ObjectID) (domain.ObjectID, error)
	// IsAncestor reports whether ancestor is reachable from descendant, a
	// commit being its own ancestor.
	IsAncestor(ctx context.Context, repo domain.RepoID, ancestor, descendant domain.ObjectID) (bool, error)
	// ListRange returns the commits reachable from head and not from exclude
	// ("exclude..head"), newest first, at most limit; more is true when the
	// range holds more. A zero exclude means the whole history of head.
	ListRange(ctx context.Context, repo domain.RepoID, exclude, head domain.ObjectID, limit int) (commits []domain.Commit, more bool, err error)
	// DiffCommits returns the statistics and the diff from commit base to
	// commit head (renames detected), bounded by limits.
	DiffCommits(ctx context.Context, repo domain.RepoID, base, head domain.ObjectID, limits domain.DiffLimits) (domain.DiffStats, domain.Diff, error)
	// CommitTree returns the tree of a commit.
	CommitTree(ctx context.Context, repo domain.RepoID, id domain.ObjectID) (domain.ObjectID, error)
	// WriteCommit stores a commit object, given as the text of the object,
	// and returns its id.
	WriteCommit(ctx context.Context, repo domain.RepoID, object []byte) (domain.ObjectID, error)
	// WriteTree returns the id of the tree that is base with the content of
	// the given files replaced. base is a tree or a commit id. An existing
	// regular (or executable) file keeps its mode. A path that does not exist
	// is created as a regular file (mode 100644), new parent directories
	// included, unless an ancestor is a file, symlink or submodule. A
	// directory, a symlink or a submodule at the path yields domain.ErrInvalid. Nothing in the refs, index or worktree of the repository
	// is touched; only objects are added.
	WriteTree(ctx context.Context, repo domain.RepoID, base domain.ObjectID, changes map[domain.TreePath][]byte) (domain.ObjectID, error)
	// UpdateBranch moves refs/heads/<branch> from old to new. A zero old
	// creates the branch and conflicts when it exists. It returns
	// domain.ErrConflict when the branch no longer points to old.
	UpdateBranch(ctx context.Context, repo domain.RepoID, branch string, old, new domain.ObjectID) error
	// DeleteBranch deletes refs/heads/<branch> if it still points to old. It
	// returns domain.ErrConflict when the branch moved or is gone.
	DeleteBranch(ctx context.Context, repo domain.RepoID, branch string, old domain.ObjectID) error
	// MergeTree merges head into base without creating a commit. When the
	// merge is not clean (or the commits share no history) Clean is false and
	// ConflictPaths lists every conflicted path, unbounded: the caller bounds
	// them (MergeTreeResult.Bounded).
	MergeTree(ctx context.Context, repo domain.RepoID, base, head domain.ObjectID) (domain.MergeTreeResult, error)
	// CountBehind counts the commits of target that head lacks, stopping at
	// limit: the raw count, at most limit. The caller interprets it
	// (domain.BoundBehind).
	CountBehind(ctx context.Context, repo domain.RepoID, head, target domain.ObjectID, limit int) (n int, err error)
}

// AutoMergeTrigger asks the auto-merge evaluator to look at the repository of
// ID id again. It only marks the repository and returns.
type AutoMergeTrigger interface {
	OnRepoChanged(ctx context.Context, id domain.RepoID)
	OnAutoMergeEnabled(ctx context.Context, id domain.RepoID)
}

// MergeabilityTrigger queues mergeability checks. It only queues the work and
// returns.
type MergeabilityTrigger interface {
	// OnBranchesMoved queues the open merge requests of the repository of ID
	// id whose source or target branch was moved or deleted by updates.
	OnBranchesMoved(ctx context.Context, id domain.RepoID, updates []domain.RefUpdate)
	// OnOpened queues a newly opened merge request of the repository of ID id.
	OnOpened(ctx context.Context, id domain.RepoID, mr domain.MergeRequest)
}

// MergeabilityReader reads the mergeability of open merge requests.
type MergeabilityReader interface {
	// Read returns the stored mergeability for mr, of the repository of ID
	// id, and targetTip, or a "checking" one (and queues a check) when there
	// is none or it is stale.
	Read(ctx context.Context, id domain.RepoID, mr domain.MergeRequest, targetTip domain.ObjectID) domain.Mergeability
}

// CommitSigner signs the commits ermite creates (ADR 0022). The private key
// never leaves it.
type CommitSigner interface {
	// PublicKey returns the public key and its fingerprint.
	PublicKey() domain.SigningPublicKey
	// Sign signs the text of a commit object and returns the armored SSH
	// signature (namespace "git") to put in its gpgsig header.
	Sign(payload []byte) (string, error)
}

// SessionStore keeps what the browser sessions of the owner (ADR 0018) need
// to survive a restart: the key that signs them and the epoch that voids them.
type SessionStore interface {
	// Key returns the 32-byte secret that signs the session cookies. The first
	// call on an empty store generates and stores it; a restart keeps it.
	Key(ctx context.Context) ([]byte, error)
	// Epoch returns the current epoch, 0 until the first BumpEpoch. A session
	// is valid only while its epoch is the current one.
	Epoch(ctx context.Context) (uint64, error)
	// BumpEpoch increments the epoch, which ends every session, and returns
	// the new value.
	BumpEpoch(ctx context.Context) (uint64, error)
}

// PasskeyStore keeps the owner's passkeys (ADR 0026) and the WebAuthn user
// handle they belong to.
type PasskeyStore interface {
	// UserHandle returns the 32-byte WebAuthn user handle of the owner. The
	// first call on an empty store generates and stores it; it never changes.
	UserHandle(ctx context.Context) ([]byte, error)
	// List returns every passkey, oldest first.
	List(ctx context.Context) ([]domain.Passkey, error)
	// Get returns the passkey with that credential id, or domain.ErrNotFound.
	Get(ctx context.Context, id []byte) (domain.Passkey, error)
	// Create stores the passkey. It returns domain.ErrAlreadyExists if the
	// credential id is taken. It does not bound the number of passkeys: the
	// use case checks domain.MaxPasskeys.
	Create(ctx context.Context, p domain.Passkey) error
	// Update replaces the stored passkey (sign count, backup state, last
	// use), or returns domain.ErrNotFound.
	Update(ctx context.Context, p domain.Passkey) error
	// Delete removes the passkey, or returns domain.ErrNotFound.
	Delete(ctx context.Context, id []byte) error
}

// PasskeyVerifier runs the WebAuthn ceremonies (ADR 0026). It hides the
// WebAuthn library: the ceremony data it hands out is opaque to the caller,
// which keeps it between the begin and the finish of a ceremony and passes it
// back untouched. Every verification failure is domain.ErrUnauthenticated,
// wrapped with a reason meant for logs, not for callers.
type PasskeyVerifier interface {
	// BeginRegistration starts the registration of a passkey for the owner.
	// options is the JSON of the credential creation options for the browser
	// ({"publicKey": {...}}); existing passkeys are excluded.
	BeginRegistration(userHandle []byte, existing []domain.Passkey) (options []byte, ceremony []byte, err error)
	// FinishRegistration checks the browser's response (the JSON of
	// PublicKeyCredential.toJSON()) and returns the new passkey, without a name
	// or creation time.
	FinishRegistration(userHandle []byte, ceremony, response []byte) (domain.Passkey, error)
	// BeginLogin starts a discoverable login. options is the JSON of the
	// credential request options for the browser ({"publicKey": {...}}).
	BeginLogin() (options []byte, ceremony []byte, err error)
	// FinishLogin checks the browser's response and returns the stored passkey
	// updated with the sign count and backup state the response reports. lookup
	// returns domain.ErrNotFound for an unknown credential id. A counter that
	// does not advance is not an error here: the returned SignCount is then the
	// stored one, and the caller, which holds the lock that orders the logins,
	// refuses it.
	FinishLogin(userHandle []byte, ceremony, response []byte, lookup func(id []byte) (domain.Passkey, error)) (domain.Passkey, error)
}

// EventBus fans events out to in-process subscribers.
type EventBus interface {
	// Publish hands the event to every subscriber without blocking. A
	// subscriber that cannot keep up loses events and receives a
	// domain.EventGap.
	Publish(ctx context.Context, ev domain.Event)
	// Subscribe returns a channel of events published from now on. The
	// channel is closed when ctx ends.
	Subscribe(ctx context.Context) <-chan domain.Event
}

// IssueLinkStore keeps which merge requests name which issues.
type IssueLinkStore interface {
	// ReplaceLinks atomically replaces an MR's links (closes is a subset of issues).
	// Added includes new links and links whose closes flag turned on.
	// Returns ErrNotFound when repo does not name the repository of repoID,
	// ErrConflict on a race.
	ReplaceLinks(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, mr int64, issues, closes []int64, ref ReferenceEvent) (added, removed []domain.IssueLink, err error)
	// EventsOfMergeRequest returns at most 500 events, oldest CreatedAt first,
	// breaking ties by issue number then sequence ID. Events can name issues
	// absent from the current links.
	EventsOfMergeRequest(ctx context.Context, id domain.RepoID, mr int64) ([]domain.IssueEvent, error)
	// LinksOfIssue returns links ascending by MR number, at most limit.
	LinksOfIssue(ctx context.Context, id domain.RepoID, issue int64, limit int) ([]domain.IssueLink, error)
	// LinksOfMergeRequest returns the issues named by an MR.
	LinksOfMergeRequest(ctx context.Context, id domain.RepoID, mr int64) ([]domain.IssueLink, error)
}

// Clock tells the time.
type Clock interface {
	Now() time.Time
}

// JournalStore keeps the owner's activity journal, ordered by time.
// *kvstore.Journal implements it.
type JournalStore interface {
	// Append stores the entry. Entries of the same time keep the order of
	// their appends, across restarts too.
	Append(ctx context.Context, e domain.JournalEntry) error
	// ListSince returns, newest first, at most limit of the entries at or
	// after since, and older than the entry with ID before when it is not
	// empty, that keep accepts (all when keep is nil). Truncated tells that
	// more were accepted. One forward scan: the memory is bounded by limit,
	// not by the range. Entries come back with their ID. A before that is not
	// an ID is domain.ErrInvalidPageToken.
	ListSince(ctx context.Context, since time.Time, before string, keep func(domain.JournalEntry) bool, limit int) (JournalList, error)
	// Prune deletes the entries before the given time and returns how many.
	Prune(ctx context.Context, before time.Time) (int, error)
}

// RefsObserver is told, synchronously and before the events of a push are
// published, that refs of a repository moved: whatever it derived from them
// is stale. *usecase.Inbox implements it (its tag warnings).
type RefsObserver interface {
	RefsChanged(id domain.RepoID)
}

// JournalRecorder writes what the use cases do to the activity journal, before
// they publish the event: a page refreshed by the event finds the entry. It
// never fails the action: an entry that cannot be written is logged.
// *usecase.Journal implements it.
type JournalRecorder interface {
	// Record appends the entry; a zero At is now.
	Record(ctx context.Context, e domain.JournalEntry)
	// OnPush records what an accepted push did: each tag created or deleted,
	// and the commits it brought to the default branch. Other refs are not
	// recorded. actor is who pushed, "" when unknown; id is the ID of the
	// repository pushed, named repo.
	OnPush(ctx context.Context, actor string, repo domain.RepoName, id domain.RepoID, updates []domain.RefUpdate)
}

// IssueLinkTrigger updates derived links without failing the primary operation.
type IssueLinkTrigger interface {
	OnMergeRequestChanged(context.Context, domain.Principal, domain.Repo, int64)
	OnMergeRequestSettled(context.Context, domain.Repo, domain.MergeRequest)
	// OnBranchesMoved reindexes the open merge requests of the repository of
	// ID id whose source branch updates moved.
	OnBranchesMoved(ctx context.Context, p domain.Principal, id domain.RepoID, updates []domain.RefUpdate)
	OnMerged(context.Context, domain.Principal, domain.Repo, domain.MergeRequest)
}

// LanguageTrigger queues the language count of a repository. It only marks
// the repository and returns. *usecase.Languages implements it.
type LanguageTrigger interface {
	OnRepoChanged(ctx context.Context, id domain.RepoID)
}

// LanguageStore keeps the language count of each repository. The count is
// derived data: it can always be computed again.
type LanguageStore interface {
	// Get returns the record of the repository of ID id, named by its
	// current name; ok is false when there is none or no repository has
	// that ID.
	Get(ctx context.Context, id domain.RepoID) (domain.RepoLanguages, bool, error)
	// Put stores rec for the repository of ID id named rec.Repo.
	// domain.ErrNotFound: the name names no repository of that ID (gone,
	// being deleted, or created again).
	Put(ctx context.Context, id domain.RepoID, rec domain.RepoLanguages) error
	// Delete removes the record of the repository of ID id named repo; a
	// missing record, or a name that names no repository of that ID, is not
	// an error and removes nothing.
	Delete(ctx context.Context, repo domain.RepoName, id domain.RepoID) error
}

// TreeFileLister lists the regular files of a commit with their sizes.
type TreeFileLister interface {
	// ListFileSizes lists the regular files (no symlinks, no submodules) of
	// the tree of commit, recursively, in tree order, at most max of them
	// (FileSizes.Truncated tells). Unknown repository or commit: ErrNotFound.
	ListFileSizes(ctx context.Context, repo domain.RepoID, commit domain.ObjectID, max int) (domain.FileSizes, error)
}

// TrafficStore records privacy-preserving hits in UTC daily and hourly buckets.
// Unique sets are capped at 10,000 per kind/bucket; overflow marks Partial and
// makes uniques a lower bound. Daily referrers retain the first 50 domains;
// subsequent new domains are dropped. Bots count separately from views.
// Reads use half-open [from, to) bucket-start windows and omit empty buckets.
// Record discards hits for missing repositories and hits whose At (admission
// time) is before the repository's CreatedAt, so traffic of a deleted
// repository never lands on a new one of the same name; it rejects invalid hits.
// Hits name their repository (the edges that admit them may know the name
// only); the reads take the repository ID.
// A large batch may be stored in several atomic parts; an error can leave
// earlier hits recorded, but never one bucket of a hit without the other.
// Daily and Hourly return oldest-first buckets. Summaries returns rows ordered
// by repository name, summing daily uniques and merging daily referrers.
// Prune counts deleted buckets, retaining starts exactly at the cutoff, and
// drops the unique sets of buckets that ended at least 1 hour earlier.
// Visitors are deduplicated only until then: a later hit for such a bucket
// counts its visitor again.
type TrafficStore interface {
	Record(ctx context.Context, batch []domain.TrafficHit) error
	Daily(ctx context.Context, id domain.RepoID, from, to time.Time) ([]domain.TrafficBucket, error)
	Hourly(ctx context.Context, id domain.RepoID, from, to time.Time) ([]domain.TrafficBucket, error)
	Summaries(ctx context.Context, from, to time.Time) ([]domain.TrafficSummary, error)
	// HourlySummaries sums hourly counts; referrers are absent.
	HourlySummaries(ctx context.Context, from, to time.Time) ([]domain.TrafficSummary, error)
	Prune(ctx context.Context, now time.Time) (int, error)
}
