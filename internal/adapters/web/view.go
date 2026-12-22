// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import "html/template"

// View models handed to the templ components. Components only loop and
// branch on these; the handlers build them from the use case results.

// Crumb is one segment of the path in the header.
type Crumb struct {
	Label   string
	Href    string
	Current bool
}

// Section is a repository tab under the header, reached by its key.
type Section struct {
	Key     string // mnemonic key
	Label   string
	Href    string
	Current bool
	// Count is shown after the label when it is not empty: the open merge
	// requests.
	Count string
}

// RefItem is a branch or tag in the ref switcher.
type RefItem struct {
	Name    string
	Href    string
	Current bool
}

// CmdItem is one target of the ":" command line.
type CmdItem struct{ Kind, Label, Href string }

// Layout is the input of the page shell.
type Layout struct {
	Archived bool
	Title    string
	// Owner is the owner's name (ERMITE_OWNER), shown when signed in.
	Owner     string
	Version   string
	SourceURL string
	Assets    Assets
	Crumbs    []Crumb
	Ref       string // ref shown in the header, "" outside a repo view
	Short     string // short sha shown after the ref
	Sections  []Section
	Repo      string
	RepoID    string
	SHA       string // full sha of the ref, for the permalink key
	RefPath   string // the URL segment that `y` rewrites: the ref name
	Heads     []RefItem
	Tags      []RefItem
	Cmd       []CmdItem
	HasRail   bool
	// Live connects the page to the event stream (/-/events).
	Live bool
	// LiveURL is the stream the page follows, with its query.
	LiveURL string
	// LiveRegions marks the repository tabs as refreshed with the page. Only
	// pages whose other content uses the same whole-page refresh set it.
	LiveRegions bool
	// PathsURL is the list of the file paths of the commit the page shows
	// (/{repo}/paths/{sha}) and BlobBase the URL its file links start with;
	// both are "" when the page has no commit to search.
	PathsURL, BlobBase string
	// Passkeys tells that the passkey routes exist: the header then links to
	// them.
	Passkeys bool
	// Lazy loads the loader of the collapsed and lazy files of a diff
	// (lazy.js): the commit, compare and merge request pages.
	Lazy bool
	// FileNav loads the script of the file tree of the rail of a file page
	// (filenav.js).
	FileNav bool
	// MR loads the script of the merge request page (mr.js).
	MR bool
	// IssueForm loads the script of the public issue form (issue-form.js).
	IssueForm bool
	// MDEditor enhances Markdown textareas on writing pages.
	MDEditor bool
	// OwnerNav is the navigation between the owner's spaces, below the top
	// row; nil for anyone else and on repository pages.
	OwnerNav *OwnerNav
}

// OwnerNav is the navigation between the owner's spaces. Current is the key of
// the shown space (home, inbox, work, activity, deps, insights). Attention and
// Work are negative when they could not be read. Deps and Insights tell
// whether those spaces exist. Live makes the navigation a live region of its
// page.
type OwnerNav struct {
	Current         string
	Attention, Work int
	Deps, Insights  bool
	Live            bool
}

// Link is a plain label + href pair.
type Link struct{ Label, Href string }

// HomeRow is one repository in the home list.
type HomeRow struct {
	Archived bool
	Release  *LatestRelease
	License  *LicenseBadge
	ID       string
	Name     string
	Href     string
	Desc     string
	// Topics classify the repository, as on GitHub.
	Topics []string
	// Active is when the repository last changed (its last push or merge),
	// ActiveAt its RFC 3339 form, "" when it never got a commit.
	Active   string
	ActiveAt string
	// Empty marks a repository without commits: never pushed, or its default
	// branch is missing or empty. A failed read does not set it.
	Empty  bool
	Cursor bool
	// Stats are the figures of the row; nil when they could not be read.
	Stats *HomeStats
	// Private marks a private repository; only set for a signed-in visitor.
	Private bool
	// Fresh marks a row that activity just updated (live updates only).
	Fresh bool
	// CI is the latest run of the default branch, nil when there is none to
	// show.
	CI *HomeCI
}

// HomeStats are the figures of a home row: commits of the default branch,
// those of the last 30 days, and the latest tag.
type HomeStats struct {
	Commits, Recent string
	// Tag is the latest tag, "" without tags; TagHref links its tree, TagWhen
	// tells when it was made.
	Tag, TagHref, TagWhen string
	// Visitors sums the daily unique visitors of the last 30 days; "" without
	// visitor data.
	Visitors string
	// Pulse is the activity curve; nil when it could not be drawn.
	Pulse *Heartbeat
	// Quiet is set when the activity of the last 90 days is all zero.
	Quiet bool
}

// HomeCI is the state of the latest run of the default branch of a repository.
type HomeCI struct {
	Href  string
	Kind  string // the mark: ok, bad, running, queued, skipped, cancelled
	Label string // the word next to it
	Title string
}

// SortLink is one way to order the home list; it links to that order.
type SortLink struct {
	Label string
	Href  string
	Mark  string // "▲" or "▼" on the current order, "" otherwise
	// State says the current direction and what the link does, for screen
	// readers (the mark is hidden from them); "" off the current order.
	State string
}

// HomePage is the repository list.
type HomePage struct {
	Sort  string
	Desc  bool
	Sorts []SortLink
	Rows  []HomeRow
}

// Fact is one key/value row of the facts block.
type Fact struct {
	Key, Val, Time string
}

// Clone is a block of copyable shell lines, one [copy] button per line.
type Clone struct {
	ID    string
	Lines []string
}

// Heading is one README outline entry.
type Heading struct {
	Level int
	ID    string
	Text  string
}

// Readme is a rendered README. HTML comes from the Markdown renderer (raw
// HTML dropped, URLs filtered) or is escaped plain text.
type Readme struct {
	Name string
	HTML template.HTML
	// Note replaces the content when the file is not rendered (too large).
	Note string
}

// CommitRow is one commit in the commit table.
type CommitRow struct {
	ID       string
	Short    string
	Subject  string
	CHref    string
	Author   string
	When     string
	WhenAt   string
	Merge    bool
	Branches []string
	Tags     []string
	Cursor   bool
	// Checks is the combined state of the CI checks of the commit; empty when
	// it has none.
	Checks ChecksSummary
	// Sig is the signature badge, nil for an unchecked or unsigned commit.
	Sig *SignatureBadge
}

// DocTab links to a root document on the summary.
type DocTab struct {
	Name, Href string
	Current    bool
}

// SummaryPage is the repository summary.
type SummaryPage struct {
	// Description is the one-line description of the repository, "" without one.
	Description string

	Docs    []DocTab
	License *LicenseBadge
	Mirror  *MirrorBadge
	Facts   []Fact
	Clone   Clone
	Recent  []CommitRow
	Readme  *Readme
	Outline []Heading
	AllHref string
	// Latest is the newest tag, nil when the repository has none.
	Latest  *LatestTag
	Release *LatestRelease
	// Actions is the recent runs of the rail, nil when the viewer cannot read
	// CI (or the server runs none).
	Actions *RecentActions
}

// LatestRelease is the published release selected as Latest by the release service.
type LatestRelease struct {
	Tag, Href, When, WhenAt, AllHref string
}

// RecentActions is the "Recent actions" block of the summary rail: the newest
// runs. With no run the block is in the page but hidden, so that the first
// run reaches it live.
type RecentActions struct {
	Runs    []RunRow
	AllHref string
}

// LatestTag is the newest tag of a repository, shown in the summary rail.
// Name is empty when there are too many tags to date them; Count and
// RefsHref still lead to the full list.
type LatestTag struct {
	Name, Href, Subject, When, WhenAt string
	Count                             int
	RefsHref                          string
}

// RefRow is a branch or a tag in the refs table.
type RefRow struct {
	Name, Href, Short, CHref, Subject, When, WhenAt string
	Default, Cursor                                 bool
	// Checks is the combined state of the CI checks of the commit.
	Checks ChecksSummary
}

// RefsPage lists the branches and tags of a repository.
type RefsPage struct {
	Branches []RefRow
	Tags     []RefRow
	Latest   string
	Default  string
	// Note says the lists were cut.
	Note string
}

// StatePage is a 404, 500 or empty-repository state.
type StatePage struct {
	Code  string // "404", "500", "empty"
	Title string
	Lines []string
	Clone *Clone
	Back  []Link
}

// LoginPage is the confirmation of a login link: a form with one button.
type LoginPage struct {
	Title  string
	Lines  []string
	Action string // where the form posts
	Button string
}

// PasskeyLoginPage is the sign-in page: one button the script drives.
type PasskeyLoginPage struct {
	Title  string
	Lines  []string
	Button string
	// Begin and Finish are the endpoints the script posts to.
	Begin, Finish string
}

// PasskeyRow is one passkey on the passkeys page.
type PasskeyRow struct {
	Name string
	// Created and LastUsed are relative ("3d ago"); the At fields are the
	// RFC 3339 forms, "" when never.
	Created, CreatedAt   string
	LastUsed, LastUsedAt string
	Synced               bool
	// Remove is where the remove form posts.
	Remove string
}

// PasskeysPage lists the passkeys and adds one.
type PasskeysPage struct {
	Rows          []PasskeyRow
	Begin, Finish string
	// Full tells that no more passkeys can be added.
	Full bool
	Max  int
}
