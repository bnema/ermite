package web

import (
	"bufio"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// ownerLiveServer is a server whose inbox answers only what the test
// expects, with deps and traffic configured.
func ownerLiveServer(t *testing.T, svc *mocks.InboxService) *Server {
	t.Helper()
	return newTestServer(t, Config{
		Repos: reposServing(t, publicRepo(t, "alpha")), Browse: homeBrowse(t), Inbox: svc,
		Deps: mocks.NewDepsService(t), Traffic: mocks.NewTrafficService(t),
		Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
	})
}

// Each owner view has its stream, the owner's alone; a view the server does
// not have or an unknown view is the unknown-topic answer.
func TestOwnerStreamPerView(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	svc := mocks.NewInboxService(t)
	cfg := Config{
		Repos: reposServing(t, publicRepo(t, "x")), Browse: mocks.NewBrowseService(t), Events: f.service(t), Inbox: svc,
		Heartbeat: time.Hour, Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
	}
	bare := httptest.NewServer(newTestServer(t, cfg))
	t.Cleanup(bare.Close)
	cfg.Deps, cfg.Traffic = mocks.NewDepsService(t), mocks.NewTrafficService(t)
	full := httptest.NewServer(newTestServer(t, cfg))
	t.Cleanup(full.Close)
	owner := map[string]string{"Cookie": CookieName + "=tok"}

	unknown, _ := open(t, full, "topic=nope&view=inbox", nil)
	want, _ := io.ReadAll(unknown.Body)
	for name, tc := range map[string]struct {
		ts    *httptest.Server
		query string
		hdr   map[string]string
	}{
		"anonymous work":        {full, "view=work", nil},
		"anonymous deps":        {full, "view=deps", nil},
		"anonymous insights":    {full, "view=insights", nil},
		"bad view":              {full, "view=summary", owner},
		"no view":               {full, "", owner},
		"deps unconfigured":     {bare, "view=deps", owner},
		"insights unconfigured": {bare, "view=insights", owner},
	} {
		resp, _ := open(t, tc.ts, "topic=owner&"+tc.query, tc.hdr)
		body, _ := io.ReadAll(resp.Body)
		assert.Equal(t, unknown.StatusCode, resp.StatusCode, name)
		assert.Equal(t, string(want), string(body), name)
	}
	assert.Zero(t, f.opened.Load(), "no watch is opened for them")

	for _, q := range []string{"view=inbox", "view=work", "view=activity", "view=deps", "view=insights"} {
		resp, _ := open(t, full, "topic=owner&"+q, owner)
		assert.Equal(t, http.StatusOK, resp.StatusCode, q)
	}
	for _, q := range []string{"view=inbox", "view=work", "view=activity"} {
		resp, _ := open(t, bare, "topic=owner&"+q, owner)
		assert.Equal(t, http.StatusOK, resp.StatusCode, q)
	}
}

// Each event refreshes the owner views that show what it changes, and every
// view when it can change the counts of the navigation. The signal reads
// nothing: the inbox mock expects no call.
func TestOwnerLiveEvents(t *testing.T) {
	t.Parallel()
	alpha := repoName(t, "alpha")
	queued := domain.RunUpdated{Run: domain.CIRun{Repo: alpha, Status: domain.CIQueued}}
	running := domain.RunUpdated{Run: domain.CIRun{Repo: alpha, Status: domain.CIInProgress}}
	done := domain.RunUpdated{Run: domain.CIRun{Repo: alpha, Status: domain.CICompleted}}
	views := []string{"inbox", "work", "activity", "deps", "insights"}
	const (
		all   = "inbox work activity deps insights"
		mrRow = "inbox work"
	)
	srv := ownerLiveServer(t, mocks.NewInboxService(t))
	for _, tc := range []struct {
		name string
		ev   domain.Event
		want string // the views that read themselves again
	}{
		{"issue submitted", domain.IssueSubmitted{Repo: alpha}, all},
		{"pending removed", domain.IssuePendingRemoved{Repo: alpha}, all},
		{"issue opened", domain.IssueOpened{}, all},
		{"issue edited", domain.IssueEdited{}, "work"},
		{"issue resolved", domain.IssueResolved{}, all},
		{"issue closed", domain.IssueClosed{}, all},
		{"issue reopened", domain.IssueReopened{}, all},
		{"issue commented", domain.IssueCommented{}, "work"},
		{"issue referenced", domain.IssueReferenced{}, ""},
		{"mr opened", domain.MergeRequestOpened{}, all},
		{"mr merged", domain.MergeRequestMerged{}, all},
		{"mr closed", domain.MergeRequestClosed{}, all},
		{"mr edited", domain.MergeRequestEdited{}, all},
		{"mr ready", domain.MergeRequestReady{}, all},
		{"auto-merge enabled", domain.MergeRequestAutoMergeEnabled{}, mrRow},
		{"auto-merge cancelled", domain.MergeRequestAutoMergeCancelled{}, mrRow},
		{"comment added", domain.CommentAdded{}, mrRow},
		{"comment edited", domain.CommentEdited{}, mrRow},
		{"comment deleted", domain.CommentDeleted{}, mrRow},
		{"comment resolved", domain.CommentResolved{}, mrRow},
		{"mergeability", domain.MergeRequestMergeability{}, ""},
		{"push", domain.PushEvent{Repo: alpha}, ""}, // never on the owner topic: its JournalUpdated is
		{"run queued", queued, all},
		{"run in progress", running, "work activity deps"},
		{"run completed", done, all},
		{"job", domain.JobUpdated{}, ""},
		{"journal", domain.JournalUpdated{Repo: alpha}, all},
		{"release published", domain.ReleasePublished{}, all},
		{"release updated", domain.ReleaseUpdated{}, ""}, // never on the owner topic
		{"deps found", domain.DependencyUpdatesFound{Repo: alpha}, all},
		{"deps changed", domain.DependencyUpdatesChanged{Repo: alpha}, all},
		{"repo updated", domain.RepoUpdated{Repo: alpha}, all},
		{"repo deleted", domain.RepoDeleted{Repo: alpha}, all},
		{"repo renamed", domain.RepoRenamed{OldName: alpha, Repo: repoName(t, "beta")}, all},
	} {
		for _, view := range views {
			ls := &liveStream{s: srv, forOwner: true, view: view}
			got, err := ls.render(withOwner(t.Context()), ports.WatchEvent{ID: "b-1", Event: tc.ev})
			require.NoError(t, err, "%s %s", tc.name, view)
			var want []fragment
			if slices.Contains(strings.Fields(tc.want), view) {
				want = refresh
			}
			assert.Equal(t, want, got, "%s %s", tc.name, view)
		}
		assert.True(t, tc.want == "" || liveEvent(ports.WatchEvent{Event: tc.ev}), "%s reaches the stream", tc.name)
	}
}

// Every owner page has its regions, the navigation included, whether it has
// something to show or not.
func TestOwnerPageRegions(t *testing.T) {
	t.Parallel()
	full := depsOverview(t)
	full.RunsEnabled = true
	for name, fx := range map[string]inboxFixture{"empty": {}, "full": full} {
		svc := mocks.NewInboxService(t)
		expectInbox(svc, fx)
		svc.EXPECT().Journal(mock.Anything, mock.Anything, mock.Anything).Return(ports.InboxJournal{}, nil).Maybe()
		f := mocks.NewTrafficService(t)
		f.EXPECT().Forge(mock.Anything, mock.Anything).Return(ports.TrafficForge{}, nil).Maybe()
		srv := newTestServer(t, Config{
			Repos: reposServing(t, publicRepo(t, "alpha")), Browse: homeBrowse(t), Inbox: svc, Deps: mocks.NewDepsService(t), Traffic: f,
			Events: (&watchProbe{release: make(chan struct{})}).service(t), Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
		})
		for path, ids := range map[string][]string{
			inboxPath:    {"attention"},
			workPath:     {"work-mrs", "work-issues"},
			activityPath: {"activity-runs", "activity-journal"},
			depsPath:     {"deps"},
			insightsPath: {"insights"},
		} {
			rec := inboxGet(srv, path, true)
			require.Equal(t, http.StatusOK, rec.Code, path)
			body := rec.Body.String()
			for _, id := range append(ids, "owner-nav") {
				assert.Regexp(t, `id="`+id+`"[^>]* data-live-region[ >]`, body, "%s %s", name, path)
			}
			assert.Equal(t, len(ids)+1, strings.Count(body, "data-live-region"), "%s %s", name, path)
			assert.NotContains(t, body, "hx-swap-oob", "%s %s", name, path)
		}
	}
}

// A stream that is not the owner topic, or a visitor who is not signed in,
// never reads the inbox, whatever its view.
func TestOwnerLiveNeedsTheOwnerTopic(t *testing.T) {
	t.Parallel()
	svc := mocks.NewInboxService(t)
	srv := ownerLiveServer(t, svc)
	ev := ports.WatchEvent{Event: domain.IssueSubmitted{Repo: repoName(t, "alpha")}}
	frags, err := (&liveStream{s: srv, forOwner: true, view: "work"}).render(t.Context(), ev)
	require.NoError(t, err)
	assert.Empty(t, frags, "anonymous")
	home, err := (&liveStream{s: srv, view: "work"}).render(withOwner(t.Context()), ports.WatchEvent{Event: domain.MergeRequestEdited{}})
	require.NoError(t, err)
	for _, f := range home {
		assert.NotEqual(t, "owner", f.event, "a home stream with view=work is not the owner's")
	}
	assert.Empty(t, (&liveStream{s: srv, forOwner: true, view: "work"}).owner(t.Context(), ev.Event))
}

// Every owner page follows the stream of its view.
func TestOwnerPagesAreLive(t *testing.T) {
	t.Parallel()
	svc := mocks.NewInboxService(t)
	expectInbox(svc, inboxFixture{})
	svc.EXPECT().Journal(mock.Anything, mock.Anything, mock.Anything).Return(ports.InboxJournal{}, nil).Maybe()
	f := mocks.NewTrafficService(t)
	f.EXPECT().Forge(mock.Anything, mock.Anything).Return(ports.TrafficForge{}, nil).Maybe()
	srv := newTestServer(t, Config{
		Repos: reposServing(t, publicRepo(t, "alpha")), Browse: homeBrowse(t), Inbox: svc, Deps: mocks.NewDepsService(t), Traffic: f,
		Events: (&watchProbe{release: make(chan struct{})}).service(t), Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
	})
	for path, want := range map[string]string{
		inboxPath:                         "/-/events?topic=owner&amp;view=inbox",
		workPath:                          "/-/events?topic=owner&amp;view=work",
		activityPath + "?range=7d":        `/-/events?topic=owner&amp;view=activity"`,
		depsPath + "?sort=name&filter=go": `/-/events?topic=owner&amp;view=deps"`,
		insightsPath:                      `/-/events?topic=owner&amp;view=insights"`,
	} {
		rec := inboxGet(srv, path, true)
		require.Equal(t, http.StatusOK, rec.Code, path)
		assert.Contains(t, rec.Body.String(), want, path)
	}
}

// The owner's home keeps today's rows and adds the owner navigation for the
// events that can change its counts, read once.
func TestOwnerHomeFollowsTheNav(t *testing.T) {
	t.Parallel()
	repo := repoName(t, "proj")
	browse := homeBrowse(t)
	browse.EXPECT().ListCommits(mock.Anything, mock.Anything, repo, mock.Anything).Return(ports.HistoryPage{Commits: homeCommits(t, 2)}, nil)
	svc := mocks.NewInboxService(t)
	srv := newTestServer(t, Config{Repos: reposServing(t, pushedRepo(t, "proj")), Browse: browse, Inbox: svc})
	ls := &liveStream{s: srv, homeNav: true}

	svc.EXPECT().Counts(mock.Anything, mock.Anything).Return(ports.OwnerCounts{Attention: 1, Work: 2}, nil).Once()
	got, err := ls.render(withOwner(t.Context()), ports.WatchEvent{Event: domain.IssueSubmitted{Repo: repo}})
	require.NoError(t, err)
	require.Len(t, got, 1, "only the navigation")
	assert.Equal(t, "owner", got[0].event)
	assert.Contains(t, got[0].html, `id="owner-nav"`)
	assert.Contains(t, got[0].html, `aria-label="Repositories" aria-current="page"`)

	got, err = ls.render(withOwner(t.Context()), ports.WatchEvent{Event: domain.PushEvent{Repo: repo}})
	require.NoError(t, err)
	require.Len(t, got, 1, "the row; the counts follow the JournalUpdated of the push")
	assert.Equal(t, "home-list", got[0].event)
	assert.Contains(t, got[0].html, `id="repo-proj"`)

	svc.EXPECT().Counts(mock.Anything, mock.Anything).Return(ports.OwnerCounts{}, nil).Once()
	got, err = ls.render(withOwner(t.Context()), ports.WatchEvent{Event: domain.JournalUpdated{Repo: repo}})
	require.NoError(t, err)
	require.Len(t, got, 1, "only the navigation")
	assert.Equal(t, "owner", got[0].event)
	assert.Contains(t, got[0].html, `id="owner-nav"`)

	svc.EXPECT().Counts(mock.Anything, mock.Anything).Return(ports.OwnerCounts{}, nil).Once()
	got, err = ls.render(withOwner(t.Context()), ports.WatchEvent{Event: domain.DependencyUpdatesFound{Repo: repo}})
	require.NoError(t, err)
	require.Len(t, got, 1, "no home row for an owner-only event")
	assert.Equal(t, "owner", got[0].event)

	for _, ev := range []domain.Event{
		domain.RunUpdated{Run: domain.CIRun{Repo: repo, ID: 9, Status: domain.CIInProgress}},
	} {
		got, err = ls.render(withOwner(t.Context()), ports.WatchEvent{Event: ev})
		require.NoError(t, err)
		for _, f := range got {
			assert.NotEqual(t, "owner", f.event, "%T: no navigation", ev)
		}
	}
	svc.AssertNumberOfCalls(t, "Counts", 3)
}

// Only the owner's home watches the owner topic; an anonymous home never
// sends the owner navigation.
func TestHomeStreamTopics(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		hdr  map[string]string
		want []string
	}{
		"anonymous": {nil, []string{"home"}},
		"owner":     {map[string]string{"Cookie": CookieName + "=tok"}, []string{"home", "owner"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &watchProbe{release: make(chan struct{}), events: []ports.WatchEvent{
				{ID: "b-1", Event: domain.IssueSubmitted{Repo: repoName(t, "x")}},
				{Gap: true},
			}}
			svc := mocks.NewInboxService(t)
			svc.EXPECT().Counts(mock.Anything, mock.Anything).Return(ports.OwnerCounts{Attention: 1}, nil).Maybe()
			srv := newTestServer(t, Config{
				Repos: reposServing(t, publicRepo(t, "x")), Browse: mocks.NewBrowseService(t), Events: f.service(t), Inbox: svc,
				Heartbeat: time.Hour, Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
			})
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)
			resp, _ := open(t, ts, "topic=home", tc.hdr)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
			var all strings.Builder
			for sc.Scan() {
				all.WriteString(sc.Text() + "\n")
				if sc.Text() == "data: gap" {
					break
				}
			}
			assert.Equal(t, tc.want, f.topics.Load())
			assert.Equal(t, name == "owner", strings.Contains(all.String(), `id="owner-nav"`))
			assert.Equal(t, name == "owner", strings.Contains(all.String(), "event: owner"))
		})
	}
}

// A form too large on an owner action names that action and returns to its
// page, even for a repository whose name contains "issues".
func TestOwnerFormTooLargeBack(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, Config{Repos: reposServing(t, publicRepo(t, "issues-x")), Browse: homeBrowse(t)})
	for path, want := range map[string]string{
		depsPath + "/issues-x/open":             "a dependency action",
		moderationPath + "/issues-x/id/approve": "a moderation action",
		"/issues-x/issues/1/close":              "an issue",
	} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("a="+strings.Repeat("b", maxFormBytes+1)))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetPathValue("repo", "issues-x")
		rec := httptest.NewRecorder()
		require.False(t, srv.form(rec, req), path)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, path)
		assert.Contains(t, rec.Body.String(), "larger than "+want+" can be", path)
	}
}
