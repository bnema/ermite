// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"bnema.dev/zerowrap"
	"github.com/a-h/templ"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// maxReadmeBytes is the largest README that is rendered in the page; a
// larger one is replaced by a note.
const maxReadmeBytes = 512 << 10

// recentCommits is how many commits the rail of the summary lists.
const recentCommits = 5

// recentRuns is how many runs the rail of the summary lists.
const recentRuns = 5

// readmeNames are the README file names in order of preference (compared
// lowercase): Markdown first.
var readmeNames = []string{"readme.md", "readme.markdown", "readme", "readme.txt"}

// summary is the page of a repository: description, README, and in the rail
// the clone URL, the facts, the recent commits and the README outline.
func (s *Server) summary(ctx context.Context, r *http.Request) (templ.Component, int, error) {
	d, err := s.loadRepo(ctx, r.PathValue("repo"))
	if err != nil {
		return nil, 0, err
	}
	if d.head == nil {
		l, st := s.emptyState(ctx, d)
		return State(l, st), http.StatusOK, nil
	}
	ref := d.head.ShortName
	now := s.cfg.Now()

	p := SummaryPage{
		Description: d.repo.Description,
		Mirror:      s.mirrorBadge(ctx, d.repo.Repo),
		AllHref:     repoHref(d.name(), "commits", ref),
		Clone:       Clone{ID: "clone-" + d.name(), Lines: []string{"git clone " + s.cloneURL(d.name())}},
	}

	commits, err := s.commitList(ctx, d.repo.Name, d.head.CommitID.String(), "", recentCommits, "")
	if err != nil {
		return nil, 0, err
	}
	branchesAt, tagsAt := namesAt(d.branches), namesAt(d.tags)
	for _, c := range commits.Commits {
		id := c.ID.String()
		row := commitRow(d.name(), c, now)
		row.Branches, row.Tags = branchesAt[id], tagsAt[id]
		p.Recent = append(p.Recent, row)
	}

	p.License = s.repositoryLicense(ctx, d.repo.Name, d.head.CommitID.String())
	p.Facts = append(s.facts(d, now), s.summaryTraffic(ctx, d.repo.Repo)...)
	p.Latest = s.latest(ctx, d)
	p.Release = s.summaryRelease(ctx, d.repo.Name, now)
	p.Actions = s.recentActions(ctx, d.repo.Name, now)

	if rd, tabs, err := s.summaryDoc(ctx, d, ref, r.URL.Query().Get("doc")); err != nil {
		return nil, 0, err
	} else if rd != nil {
		p.Readme, p.Outline, p.Docs = rd.readme, rd.outline, tabs
	}

	l := s.repoLayout(ctx, d, "summary")
	l.Title = d.name() + " · " + s.instance
	l.Live, l.LiveURL = true, liveURL("repo:"+d.name(), "view=summary")
	l.HasRail = true
	return Summary(l, p), http.StatusOK, nil
}

// maxTagDates is the most tags whose commit dates are read to name the
// latest one; with more, the rail shows the count only.
const maxTagDates = 20

// latest is the newest tag of the repository for the rail, nil without tags.
func (s *Server) latest(ctx context.Context, d *repoData) *LatestTag {
	n := len(d.tags)
	if n == 0 {
		return nil
	}
	lt := &LatestTag{Count: n, RefsHref: repoHref(d.name(), "refs")}
	if n <= maxTagDates {
		if name, c := latestTag(d.tags, s.commitsOf(ctx, d.repo.Name, d.tags)); name != "" {
			lt.Name, lt.Href = name, repoHref(d.name(), "tree", name)
			lt.Subject, lt.When, lt.WhenAt = c.subject, c.when, c.whenAt
		}
	}
	return lt
}

// facts are the key/value rows of the rail.
func (s *Server) facts(d *repoData, now time.Time) []Fact {
	fs := []Fact{
		lastPushFact(d.repo, now),
		{Key: "branch", Val: d.head.ShortName + " · " + plural(len(d.branches), "branch", "branches")},
	}
	if c := d.repo.CreatedAt; !c.IsZero() {
		fs = append(fs, Fact{Key: "created", Val: absolute(c), Time: rfc3339(c)})
	}
	return fs
}

// summaryTraffic adds optional traffic facts after the repository access check.
// An unavailable reader must not prevent repository browsing.
func (s *Server) summaryTraffic(ctx context.Context, repo domain.Repo) []Fact {
	traffic, ok := s.cfg.Traffic.(TrafficSummaryReader)
	if !ok {
		return nil
	}
	counts, err := traffic.RepoSummary(ctx, repo.ID)
	if err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Warn().Err(err).Str("repo", repo.Name.String()).Msg("read the traffic of the summary rail")
		return nil
	}
	return []Fact{
		{Key: "views (30d)", Val: grouped(int(counts.Views)) + " · " + grouped(int(counts.ViewUniques)) + " unique"},
		{Key: "clones (30d)", Val: grouped(int(counts.Clones)) + " · " + grouped(int(counts.CloneUniques)) + " unique"},
	}
}

// lastPushFact is the "last push" fact of a repository; the live updates
// render it again.
func lastPushFact(r ports.RepoView, now time.Time) Fact {
	last := Fact{Key: "last push", Val: "never", ID: "last-push-" + r.Name.String()}
	if t := r.PushedAt; !t.IsZero() {
		last.Val = ago(now, t) + " · " + absolute(t)
		last.Time = rfc3339(t)
	}
	return last
}

// latestTag is the tag whose commit is the newest.
func latestTag(tags []domain.Ref, commits map[string]refCommit) (string, refCommit) {
	var name string
	var best refCommit
	for _, t := range tags {
		c, ok := commits[t.CommitID.String()]
		if ok && c.short != "" && (name == "" || c.at > best.at) {
			name, best = t.ShortName, c
		}
	}
	return name, best
}

// renderedReadme is the README of a repository, ready for the page.
type renderedReadme struct {
	readme  *Readme
	outline []Heading
}

// summaryDoc renders only a listed root document; unknown selections use the first.
func (s *Server) summaryDoc(ctx context.Context, d *repoData, ref, selected string) (*renderedReadme, []DocTab, error) {
	rev := d.head.CommitID.String()
	tree, err := s.getTree(ctx, d.repo.Name, rev, "", false)
	if err != nil {
		return nil, nil, err
	}
	entries := summaryDocs(tree.Entries)
	if len(entries) == 0 {
		return nil, nil, nil
	}
	index := 0
	for i, e := range entries {
		if e.Name == selected {
			index = i
			break
		}
		if strings.EqualFold(e.Name, selected) {
			index = i
		}
	}
	tabs := make([]DocTab, 0, len(entries))
	for i, e := range entries {
		tabs = append(tabs, DocTab{Name: e.Name, Href: "?doc=" + url.QueryEscape(e.Name), Current: i == index})
	}
	rd, err := s.renderDoc(ctx, d.repo.Name, rev, ref, "", entries[index])
	return rd, tabs, err
}

// summaryDocs lists the preferred README, then the common project documents.
func summaryDocs(entries []domain.TreeEntry) []domain.TreeEntry {
	var docs []domain.TreeEntry
	groups := [][]string{readmeNames}
	for _, base := range []string{"license", "licence", "copying", "contributing", "code_of_conduct", "security"} {
		groups = append(groups, []string{base, base + ".md", base + ".markdown", base + ".txt"})
	}
	for g, names := range groups {
		for _, name := range names {
			for _, e := range entries {
				if (e.Kind == domain.EntryFile || e.Kind == domain.EntryExecutable) && strings.EqualFold(e.Name, name) {
					docs = append(docs, e)
				}
			}
			if g == 0 && len(docs) > 0 {
				break
			}
		}
	}
	return docs
}

// renderDoc shares the README limits and rendering with the summary documents.
//
//hexcheck:ignore suspicious-business-logic-in-adapter reads and renders a root document to show; display only
func (s *Server) renderDoc(ctx context.Context, repo domain.RepoName, rev, ref, dir string, entry domain.TreeEntry) (*renderedReadme, error) {
	best := &entry
	rd := &Readme{Name: best.Name}
	if best.Size > maxReadmeBytes {
		rd.Note = best.Name + " is too large to show here (" + humanSize(best.Size) + ")."
		return &renderedReadme{readme: rd}, nil
	}
	body, binary, err := s.readBlob(ctx, repo, rev, best.Path, maxReadmeBytes)
	if err != nil {
		return nil, err
	}
	if binary {
		rd.Note = best.Name + " is not text."
		return &renderedReadme{readme: rd}, nil
	}
	name := strings.ToLower(best.Name)
	if strings.HasSuffix(name, ".md") || strings.HasSuffix(name, ".markdown") {
		h, outline, err := s.md.render(body, repo.String(), ref, dir)
		if err == nil {
			rd.HTML = h
			return &renderedReadme{readme: rd, outline: outline}, nil
		}
		log := zerowrap.FromCtx(ctx)
		log.Warn().Err(err).Str("repo", repo.String()).Msg("render README, showing plain text")
	}
	rd.HTML = template.HTML("<pre>" + html.EscapeString(string(body)) + "</pre>") // #nosec G203 -- escaped
	return &renderedReadme{readme: rd}, nil
}

// readBlob reads a file, at most limit bytes. It reports a binary file
// without its content.
func (s *Server) readBlob(ctx context.Context, repo domain.RepoName, rev, path string, limit int64) (body []byte, binary bool, err error) {
	info, rc, err := s.openBlobAt(ctx, repo, rev, path)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rc.Close() }()
	if info.Binary {
		return nil, true, nil
	}
	body, err = io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, false, err
	}
	if int64(len(body)) > limit {
		return body[:limit], false, nil
	}
	return body, false, nil
}

// humanSize formats a size in bytes.
func humanSize(n int64) string {
	switch {
	case n < 1024:
		return itoa(int(n)) + " B"
	case n < 1<<20:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	case n < 1<<30:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
}

// recentActions is the newest runs for the rail, as the caller of the request
// sees them (the permission of the actions page). It is nil when the server
// runs no CI or the caller cannot read it; a failure of the read is logged and
// the page goes on without, since the code does not depend on CI.
func (s *Server) recentActions(ctx context.Context, repo domain.RepoName, now time.Time) *RecentActions {
	if s.cfg.Runs == nil {
		return nil
	}
	a, err := s.listRecentActions(ctx, repo, now)
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Err(err).Str("repo", repo.String()).Msg("read the recent runs")
		}
		return nil
	}
	return &a
}

// listRecentActions reads the newest runs of a repository.
func (s *Server) listRecentActions(ctx context.Context, repo domain.RepoName, now time.Time) (RecentActions, error) {
	page, err := s.cfg.Runs.ListRuns(ctx, principal(ctx), repo, ports.ListRunsParams{PageSize: recentRuns})
	if err != nil {
		return RecentActions{}, err
	}
	a := RecentActions{AllHref: actionsBase(repo.String())}
	for _, run := range page.Runs {
		a.Runs = append(a.Runs, s.runRow(repo.String(), run, now))
	}
	return a, nil
}

// summaryRelease uses the same Latest selection as the releases page. A
// missing service or an unavailable release must not prevent repository browsing.
func (s *Server) summaryRelease(ctx context.Context, repo domain.RepoName, now time.Time) *LatestRelease {
	if s.cfg.Releases == nil {
		return nil
	}
	rel, err := s.cfg.Releases.GetRelease(ctx, principal(ctx), repo, ports.ReleaseRef{Latest: true})
	if err != nil {
		if !errors.Is(err, domain.ErrNotFound) {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Err(err).Str("repo", repo.String()).Msg("read the latest release")
		}
		return nil
	}
	if rel.Draft || rel.PublishedAt.IsZero() {
		return nil
	}
	return &LatestRelease{Tag: rel.Tag, Href: releaseHref(repo.String(), rel.Tag), When: ago(now, rel.PublishedAt), WhenAt: rfc3339(rel.PublishedAt), AllHref: releasesBase(repo.String())}
}
