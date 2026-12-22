// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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

func issueRepoView(t testing.TB, mode domain.IssuesMode) ports.RepoView {
	t.Helper()
	v := publicRepo(t, "proj")
	v.Settings.Issues = mode
	return v
}

func testIssue(t testing.TB, n int64, state domain.IssueState, title, body string) domain.Issue {
	t.Helper()
	ti, err := domain.ParseIssueTitle(title)
	require.NoError(t, err)
	b, err := domain.ParseIssueBody(body)
	require.NoError(t, err)
	return domain.Issue{
		Repo: repoName(t, "proj"), Number: n, Title: ti, Body: b, State: state, Author: "owner",
		CreatedAt: time.Now().Add(-time.Hour), UpdatedAt: time.Now().Add(-time.Minute),
	}
}

type issueRig struct {
	srv    *Server
	issues *mocks.IssueService
	nums   *mocks.IssueNumberResolver
	mrs    *mocks.MergeRequestService
}

// newIssueRig serves proj with the given mode, signed in as the owner when
// the cookie "tok" is sent.
func newIssueRig(t *testing.T, mode domain.IssuesMode, withNumbers bool) *issueRig {
	t.Helper()
	r := &issueRig{issues: mocks.NewIssueService(t), mrs: mocks.NewMergeRequestService(t)}
	browse := mocks.NewBrowseService(t)
	browse.EXPECT().ListRefs(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
	r.mrs.EXPECT().CountOpen(mock.Anything, mock.Anything, mock.Anything).Return(0, nil).Maybe()
	r.issues.EXPECT().CountOpen(mock.Anything, mock.Anything, mock.Anything).Return(0, nil).Maybe()
	cfg := Config{
		Repos: reposServing(t, issueRepoView(t, mode)), Browse: browse, MergeRequests: r.mrs, Issues: r.issues,
		Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{},
	}
	if withNumbers {
		r.nums = mocks.NewIssueNumberResolver(t)
		cfg.IssueNumbers = r.nums
	}
	r.srv = newTestServer(t, cfg)
	return r
}

func (r *issueRig) do(method, path string, owner bool, form url.Values) *httptest.ResponseRecorder {
	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, body)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", testPublicURL)
	}
	if owner {
		req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	}
	rec := httptest.NewRecorder()
	r.srv.ServeHTTP(rec, req)
	return rec
}

func TestIssueList(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	r.issues.EXPECT().List(mock.Anything, mock.Anything, repoName(t, "proj"), ports.ListIssuesParams{State: domain.IssueStateOpen, PageSize: pageSize}).
		Return(ports.IssuePage{Issues: []domain.Issue{testIssue(t, 3, domain.IssueStateOpen, "crash <b>on</b> start", "")}, NextPageToken: "tok2"}, nil)
	r.issues.EXPECT().List(mock.Anything, mock.Anything, repoName(t, "proj"), ports.ListIssuesParams{State: domain.IssueStateClosed, PageSize: pageSize}).
		Return(ports.IssuePage{Issues: []domain.Issue{testIssue(t, 2, domain.IssueStateClosed, "old", "")}}, nil)

	rec := r.do("GET", "/proj/issues", false, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	body := rec.Body.String()
	assert.Contains(t, body, `href="/proj/issues/3"`)
	assert.Contains(t, body, `class="list-toolbar"`)
	assert.NotContains(t, body, `<aside class="rail"`)
	assert.Contains(t, body, `href="/proj/issues" aria-current="page"`)
	assert.Contains(t, body, "crash &lt;b&gt;on&lt;/b&gt; start")
	assert.Contains(t, body, `href="/proj/issues?page=tok2"`, "older page")
	assert.Contains(t, body, `href="/proj/issues?state=closed"`, "closed tab")
	assert.Contains(t, body, `href="/proj/issues" data-key="g i"`, "the Issues tab")
	assert.NotContains(t, body, "New issue", "no form for an anonymous visitor")
	assert.Equal(t, "no-cache", rec.Header().Get("Cache-Control"))

	closed := r.do("GET", "/proj/issues?state=closed", false, nil)
	require.Equal(t, 200, closed.Code)
	assert.Contains(t, closed.Body.String(), `href="/proj/issues/2"`)
	assert.Contains(t, closed.Body.String(), `href="/proj/issues?state=closed" aria-current="page"`)

	assert.Equal(t, 404, r.do("GET", "/proj/issues?state=weird", false, nil).Code)

	owner := r.do("GET", "/proj/issues", true, nil)
	require.Equal(t, 200, owner.Code)
	assert.Contains(t, owner.Body.String(), `href="/proj/issues/new"`)
	assert.Equal(t, "private, no-store", owner.Header().Get("Cache-Control"))
}

func TestIssueShow(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesPublic, false)
	c := domain.IssueComment{ID: 1, Author: "owner", CreatedAt: time.Now()}
	c.Text, _ = domain.ParseIssueBody("## Title\n\n- item\n\n`code`\n\nsee https://example.org <script>x</script> [bad](javascript:alert(1))")
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "proj"), int64(5)).Return(ports.IssueDetail{
		Issue:    testIssue(t, 5, domain.IssueStateOpen, "bug", "# Title\n\n**bold**\n\n<script>alert(1)</script>"),
		Comments: []domain.IssueComment{c},
	}, nil)

	anon := r.do("GET", "/proj/issues/5", false, nil)
	require.Equal(t, 200, anon.Code, anon.Body.String())
	body := anon.Body.String()
	assert.Contains(t, body, "<strong>bold</strong>", "Markdown body")
	assert.NotContains(t, body, "<script>alert")
	assert.Contains(t, body, `id="c1"`)
	assert.Contains(t, body, `href="https://example.org"`)
	assert.Contains(t, body, `<h2 id="c1-title">Title</h2>`)
	assert.Contains(t, body, "<li>item</li>")
	assert.Contains(t, body, "<code>code</code>")
	assert.NotContains(t, body, "<script>x")
	assert.NotContains(t, body, `href="javascript:`)
	assert.NotContains(t, body, `class="cform"`)
	assert.NotContains(t, body, "/proj/issues/5/close")
	assert.Contains(t, body, `view=issue`)

	owner := r.do("GET", "/proj/issues/5", true, nil)
	require.Equal(t, 200, owner.Code)
	assert.Contains(t, owner.Body.String(), `action="/proj/issues/5/comments"`)
	assert.Contains(t, owner.Body.String(), `action="/proj/issues/5/close"`)
	assert.NotContains(t, owner.Body.String(), "/proj/issues/5/reopen")

	assert.Equal(t, 404, r.do("GET", "/proj/issues/05", false, nil).Code)
	assert.Equal(t, 404, r.do("GET", "/proj/issues/x", false, nil).Code)
}

func TestIssueShowClosedOffersReopen(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(5)).Return(ports.IssueDetail{
		Issue: testIssue(t, 5, domain.IssueStateClosed, "bug", ""),
	}, nil)
	owner := r.do("GET", "/proj/issues/5", true, nil)
	require.Equal(t, 200, owner.Code)
	assert.Contains(t, owner.Body.String(), `action="/proj/issues/5/reopen"`)
	assert.NotContains(t, owner.Body.String(), "/proj/issues/5/close")
}

func TestIssueNotFound(t *testing.T) {
	t.Parallel()
	// Mode off: the pages and the tab are not there; the use case is not asked.
	off := newIssueRig(t, domain.IssuesOff, false)
	for _, p := range []string{"/proj/issues", "/proj/issues/1", "/proj/issues/new"} {
		assert.Equal(t, 404, off.do("GET", p, true, nil).Code, p)
	}
	summary := off.do("GET", "/proj", false, nil)
	require.Equal(t, 200, summary.Code)
	assert.NotContains(t, summary.Body.String(), `data-key="g i"`)

	// The mode is unset in the settings: off as well.
	unset := newIssueRig(t, "", false)
	assert.Equal(t, 404, unset.do("GET", "/proj/issues", false, nil).Code)

	// An unknown repository.
	assert.Equal(t, 404, off.do("GET", "/nope/issues", false, nil).Code)

	// A private repository, for an anonymous visitor.
	priv := mocks.NewRepoService(t)
	priv.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).Return(domain.Repo{}, domain.ErrNotFound)
	priv.EXPECT().CurrentName(mock.Anything, mock.Anything, mock.Anything).Return(domain.RepoName{}, domain.ErrNotFound)
	browse := mocks.NewBrowseService(t)
	srv := newTestServer(t, Config{Repos: priv, Browse: browse, Issues: mocks.NewIssueService(t)})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/proj/issues/1", nil))
	assert.Equal(t, 404, rec.Code)

	// The use case says not found for a number nobody has.
	r := newIssueRig(t, domain.IssuesOwner, false)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(9)).Return(ports.IssueDetail{}, domain.ErrNotFound)
	assert.Equal(t, 404, r.do("GET", "/proj/issues/9", false, nil).Code)
}

func TestIssueNewForm(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	assert.Equal(t, 404, r.do("GET", "/proj/issues/new", false, nil).Code, "owner only")
	rec := r.do("GET", "/proj/issues/new", true, nil)
	require.Equal(t, 200, rec.Code)
	assert.Contains(t, rec.Body.String(), `action="/proj/issues"`)
	assert.Contains(t, rec.Body.String(), `name="title"`)
}

func TestIssuePosts(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	name := repoName(t, "proj")
	r.issues.EXPECT().Create(mock.Anything, domain.Owner(), name, ports.CreateIssueParams{Title: "t", Body: "a\nb"}).
		Return(testIssue(t, 7, domain.IssueStateOpen, "t", ""), nil)
	r.issues.EXPECT().AddComment(mock.Anything, domain.Owner(), name, int64(7), "hi\nthere").
		Return(domain.IssueComment{ID: 4}, nil)
	r.issues.EXPECT().Close(mock.Anything, domain.Owner(), name, int64(7)).Return(domain.Issue{}, nil)
	r.issues.EXPECT().Reopen(mock.Anything, domain.Owner(), name, int64(7)).Return(domain.Issue{}, domain.ErrPreconditionFailed)

	rec := r.do("POST", "/proj/issues", true, url.Values{"title": {"t"}, "body": {"a\r\nb"}})
	assert.Equal(t, 303, rec.Code)
	assert.Equal(t, "/proj/issues/7", rec.Header().Get("Location"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	rec = r.do("POST", "/proj/issues/7/comments", true, url.Values{"text": {"hi\r\nthere"}})
	assert.Equal(t, 303, rec.Code)
	assert.Equal(t, "/proj/issues/7#c4", rec.Header().Get("Location"))

	rec = r.do("POST", "/proj/issues/7/close", true, nil)
	assert.Equal(t, 303, rec.Code)
	assert.Equal(t, "/proj/issues/7", rec.Header().Get("Location"))

	rec = r.do("POST", "/proj/issues/7/reopen", true, nil)
	assert.Equal(t, 409, rec.Code, "a refused action is a state page")
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
}

func TestIssuePostsRefusedWithoutSession(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesPublic, false) // no write use case call is expected
	for _, p := range []string{"/proj/issues", "/proj/issues/7/comments", "/proj/issues/7/close", "/proj/issues/7/reopen"} {
		assert.Equal(t, 403, r.do("POST", p, false, url.Values{"title": {"t"}}).Code, p+" anonymous")
		req := httptest.NewRequest("POST", p, nil)
		req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
		rec := httptest.NewRecorder()
		r.srv.ServeHTTP(rec, req)
		assert.Equal(t, 403, rec.Code, p+" without Origin")
	}
}

func TestIssueRoutesAbsentWithoutService(t *testing.T) {
	t.Parallel()
	browse := mocks.NewBrowseService(t)
	browse.EXPECT().ListRefs(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
	srv := newTestServer(t, Config{Repos: reposServing(t, issueRepoView(t, domain.IssuesOwner)), Browse: browse})
	for _, p := range []string{"/proj/issues", "/proj/issues/1"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest("GET", p, nil))
		assert.Equal(t, 404, rec.Code, p)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest("GET", "/proj", nil))
	assert.NotContains(t, rec.Body.String(), `data-key="g i"`)
}

func TestIssueNumberRedirects(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, true)
	name := repoName(t, "proj")
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, name, mock.Anything).Return(ports.IssueDetail{}, domain.ErrNotFound)
	r.mrs.EXPECT().Get(mock.Anything, mock.Anything, name, mock.Anything, mock.Anything).Return(ports.MergeRequestDetail{}, domain.ErrNotFound)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, name, int64(1)).Return(domain.NumberMergeRequest, nil)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, name, int64(2)).Return(domain.NumberIssue, nil)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, name, int64(3)).Return(domain.NumberNone, nil)

	rec := r.do("GET", "/proj/issues/1", false, nil)
	assert.Equal(t, 303, rec.Code)
	assert.Equal(t, "/proj/merge-requests/1", rec.Header().Get("Location"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	rec = r.do("GET", "/proj/merge-requests/2", false, nil)
	assert.Equal(t, 303, rec.Code)
	assert.Equal(t, "/proj/issues/2", rec.Header().Get("Location"))

	assert.Equal(t, 404, r.do("GET", "/proj/issues/3", false, nil).Code)
	assert.Equal(t, 404, r.do("GET", "/proj/merge-requests/3", false, nil).Code)
}

func TestIssueNumberNoRedirectWithoutResolver(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(1)).Return(ports.IssueDetail{}, domain.ErrNotFound)
	r.mrs.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(1), mock.Anything).Return(ports.MergeRequestDetail{}, domain.ErrNotFound)
	assert.Equal(t, 404, r.do("GET", "/proj/issues/1", false, nil).Code)
	assert.Equal(t, 404, r.do("GET", "/proj/merge-requests/1", false, nil).Code)
}

func TestIssueLiveRefreshSignals(t *testing.T) {
	t.Parallel()
	// No service is configured: rendering the content-free signal must not read
	// a store or call a use case. A nil service would panic if one were called.
	r := &issueRig{srv: &Server{}}
	issue := testIssue(t, 5, domain.IssueStateOpen, "bug", "")
	other := testIssue(t, 6, domain.IssueStateOpen, "other", "")
	mr := domain.MergeRequest{Repo: issue.Repo, Number: 2, State: domain.MRStateOpen}
	cases := []struct {
		name string
		ev   domain.Event
		view string
		n    string
		want string // "refresh", "mr-notice", or "" for nothing
	}{
		{"list opened", domain.IssueOpened{Issue: issue}, "issues", "", "refresh"},
		{"list edited", domain.IssueEdited{Issue: issue, ChangedFields: []string{"body"}}, "issues", "", "refresh"},
		{"list commented updates row time", domain.IssueCommented{Repo: issue.Repo, Number: 5}, "issues", "", "refresh"},
		{"list closed", domain.IssueClosed{Issue: issue}, "issues", "", "refresh"},
		{"list reopened", domain.IssueReopened{Issue: issue}, "issues", "", "refresh"},
		{"list resolved", domain.IssueResolved{Issue: issue}, "issues", "", "refresh"},
		{"list ignores reference", domain.IssueReferenced{Repo: issue.Repo, Issue: 5, MergeRequest: 2}, "issues", "", ""},
		{"list MR opened changes tab", domain.MergeRequestOpened{MergeRequest: mr}, "issues", "", "refresh"},
		{"list MR closed changes tab", domain.MergeRequestClosed{MergeRequest: mr}, "issues", "", "refresh"},
		{"list MR merged changes tab", domain.MergeRequestMerged{MergeRequest: mr}, "issues", "", "refresh"},
		{"list MR ready leaves list", domain.MergeRequestReady{MergeRequest: mr}, "issues", "", ""},
		{"list push", domain.PushEvent{Repo: issue.Repo}, "issues", "", ""},
		{"issue opened changes tab", domain.IssueOpened{Issue: other}, "issue", "5", "refresh"},
		{"issue closed changes tab", domain.IssueClosed{Issue: other}, "issue", "5", "refresh"},
		{"issue reopened changes tab", domain.IssueReopened{Issue: other}, "issue", "5", "refresh"},
		{"issue resolved changes tab", domain.IssueResolved{Issue: other}, "issue", "5", "refresh"},
		{"issue edited", domain.IssueEdited{Issue: issue}, "issue", "5", "refresh"},
		{"issue edit of another", domain.IssueEdited{Issue: other}, "issue", "5", ""},
		{"issue commented", domain.IssueCommented{Repo: issue.Repo, Number: 5}, "issue", "5", "refresh"},
		{"issue comment of another", domain.IssueCommented{Repo: issue.Repo, Number: 6}, "issue", "5", ""},
		{"issue referenced", domain.IssueReferenced{Repo: issue.Repo, Issue: 5, MergeRequest: 2}, "issue", "5", "refresh"},
		{"issue reference of another", domain.IssueReferenced{Repo: issue.Repo, Issue: 6, MergeRequest: 2}, "issue", "5", ""},
		{"issue MR opened changes tab", domain.MergeRequestOpened{MergeRequest: mr}, "issue", "5", "refresh"},
		{"issue MR closed changes tab", domain.MergeRequestClosed{MergeRequest: mr}, "issue", "5", "refresh"},
		{"issue MR merged changes tab", domain.MergeRequestMerged{MergeRequest: mr}, "issue", "5", "refresh"},
		{"issue MR ready changes reference title", domain.MergeRequestReady{MergeRequest: mr}, "issue", "5", "refresh"},
		{"issue MR edit changes reference title", domain.MergeRequestEdited{MergeRequest: mr, ChangedFields: []string{"title"}}, "issue", "5", "refresh"},
		{"issue MR edit without fields refreshes", domain.MergeRequestEdited{MergeRequest: mr}, "issue", "5", "refresh"},
		{"issue MR description edit leaves references", domain.MergeRequestEdited{MergeRequest: mr, ChangedFields: []string{"description"}}, "issue", "5", ""},
		{"issue MR target edit leaves references", domain.MergeRequestEdited{MergeRequest: mr, ChangedFields: []string{"target_branch"}}, "issue", "5", ""},
		{"list MR edit leaves list", domain.MergeRequestEdited{MergeRequest: mr}, "issues", "", ""},
		{"issue push", domain.PushEvent{Repo: issue.Repo}, "issue", "5", ""},
		{"MR edit keeps notice", domain.MergeRequestEdited{MergeRequest: mr}, "mr", "2", "mr-notice"},
		{"MR list refreshes", domain.MergeRequestClosed{MergeRequest: mr}, "mrs", "", "refresh"},
		{"summary tabs count issues", domain.IssueClosed{Issue: issue}, "summary", "", "refresh"},
		{"unrelated view", domain.IssueClosed{Issue: issue}, "actions", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ev := ports.WatchEvent{Event: c.ev}
			assert.True(t, liveEvent(ev), c.ev.EventKind())
			got, err := (&liveStream{s: r.srv, repo: "proj", view: c.view, n: c.n}).render(t.Context(), ev)
			require.NoError(t, err)
			if c.want == "" {
				assert.Empty(t, got)
				return
			}
			require.Len(t, got, 1)
			assert.Equal(t, c.want, got[0].event)
			if c.want == "refresh" {
				assert.Equal(t, "refresh", got[0].html, "the signal has no HTML")
			} else {
				assert.Contains(t, got[0].html, "reload")
			}
		})
	}
}

func TestIssueRepoUpdatedRefresh(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		view ports.RepoView
		want string
	}{
		{name: "issues disabled", view: issueRepoView(t, domain.IssuesOff), want: "gap"},
		{name: "default branch changed", view: func() ports.RepoView {
			v := issueRepoView(t, domain.IssuesOwner)
			v.DefaultBranch = "trunk"
			return v
		}(), want: "refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := &Server{cfg: Config{Repos: reposServing(t, tc.view), Issues: mocks.NewIssueService(t)}}
			for _, view := range []string{"issues", "issue"} {
				got, err := (&liveStream{s: srv, repo: "proj", view: view, n: "5"}).render(t.Context(), ports.WatchEvent{Event: domain.RepoUpdated{Repo: repoName(t, "proj")}})
				require.NoError(t, err)
				require.Len(t, got, 1, view)
				assert.Equal(t, tc.want, got[0].event, view)
				assert.Equal(t, tc.want, got[0].html, view)
			}
		})
	}
}

func TestIssueLiveRegions(t *testing.T) {
	t.Parallel()
	for _, rows := range []bool{false, true} {
		t.Run("list rows="+boolText(rows), func(t *testing.T) {
			t.Parallel()
			r := newIssueRig(t, domain.IssuesOwner, false)
			var issues []domain.Issue
			if rows {
				issues = []domain.Issue{testIssue(t, 3, domain.IssueStateOpen, "crash", "")}
			}
			r.issues.EXPECT().List(mock.Anything, mock.Anything, repoName(t, "proj"), ports.ListIssuesParams{State: domain.IssueStateOpen, PageSize: pageSize}).Return(ports.IssuePage{Issues: issues, NextPageToken: "next"}, nil)
			body := r.do("GET", "/proj/issues", false, nil).Body.String()
			assert.Contains(t, body, `<nav class="tabs" aria-label="Sections" id="repo-tabs" data-live-region>`)
			assert.Contains(t, body, `<div id="issue-toolbar" class="list-toolbar" data-live-region>`)
			assert.Contains(t, body, `<div id="issue-list" data-live-region><h2 class="rule-h">`)
			assert.Contains(t, body, `<span class="count">`+map[bool]string{false: "0", true: "1"}[rows]+`</span></h2>`)
			if rows {
				assert.Contains(t, body, `<table class="list mrs"`)
			} else {
				assert.Contains(t, body, `<p class="lede dim">no open issues.</p>`)
			}
			assert.Contains(t, body, `<nav class="pager" aria-label="Pages">`)
			filter := strings.Index(body, `id="issue-filter"`)
			toolbar := strings.Index(body, `id="issue-toolbar"`)
			toolbarEnd := strings.Index(body, `</nav></div><div class="filter">`)
			list := strings.Index(body, `id="issue-list"`)
			require.NotEqual(t, -1, filter, "the filter is present")
			require.NotEqual(t, -1, toolbar, "the toolbar is present")
			require.NotEqual(t, -1, toolbarEnd, "the toolbar closes before the filter")
			require.NotEqual(t, -1, list, "the list is present")
			assert.Less(t, filter, list, "the filter stays outside the region")
			assert.Less(t, toolbar, list, "the toolbar stays outside the region")
			assert.Less(t, toolbarEnd, filter, "the filter stays outside the toolbar")
			assert.NotContains(t, body, `id="mr-notice"`)
		})
	}

	t.Run("paginated list has no tabs region", func(t *testing.T) {
		t.Parallel()
		r := newIssueRig(t, domain.IssuesOwner, false)
		r.issues.EXPECT().List(mock.Anything, mock.Anything, repoName(t, "proj"), ports.ListIssuesParams{State: domain.IssueStateOpen, PageSize: pageSize, PageToken: "next"}).Return(ports.IssuePage{}, nil)
		body := r.do("GET", "/proj/issues?page=next", false, nil).Body.String()
		assert.Contains(t, body, `<div id="issue-toolbar" class="list-toolbar" data-live-region>`)
		assert.Contains(t, body, `<div id="issue-list" data-live-region>`)
		assert.NotContains(t, body, `id="repo-tabs"`)
		assert.NotContains(t, body, `class="hint-live"`)
	})

	for _, comments := range []bool{false, true} {
		t.Run("issue comments="+boolText(comments), func(t *testing.T) {
			t.Parallel()
			r := newIssueRig(t, domain.IssuesOwner, false)
			detail := ports.IssueDetail{Issue: testIssue(t, 5, domain.IssueStateOpen, "bug", "description")}
			if comments {
				text, err := domain.ParseIssueBody("hello")
				require.NoError(t, err)
				detail.Comments = []domain.IssueComment{{ID: 1, Text: text}}
			}
			r.issues.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "proj"), int64(5)).Return(detail, nil).Once()
			body := r.do("GET", "/proj/issues/5", true, nil).Body.String()
			assert.Contains(t, body, `<nav class="tabs" aria-label="Sections" id="repo-tabs" data-live-region>`)
			assert.Contains(t, body, `<section id="issue-header" class="mr-card issue-card" data-live-region>`)
			assert.Contains(t, body, `<div id="issue-comments" data-live-region><h2 class="rule-h" id="comments">`)
			assert.Contains(t, body, `<ol id="issue-timeline"`)
			if comments {
				assert.Contains(t, body, `id="c1"`)
				assert.NotContains(t, body, `id="issue-no-comments"`)
				assert.Contains(t, body, `</ol></div><div id="form-cf-general">`, "the form is outside the closed comments region")
			} else {
				assert.Contains(t, body, `<p id="issue-no-comments" class="dim">no comments yet.</p></div><div id="form-cf-general">`)
			}
			assert.NotContains(t, body, `id="mr-notice"`)
		})
	}
}

func TestRepoTabsRegionOnlyOnLiveIssuePages(t *testing.T) {
	t.Parallel()
	withoutTabs := renderToString(t, Header(Layout{Sections: []Section{{Label: "Issues", Count: "2"}}}))
	assert.NotContains(t, withoutTabs, `data-live-region`)
}

func TestIssueShowReferences(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesPublic, true)
	title, err := domain.ParseMRTitle("fix <b>it</b>")
	require.NoError(t, err)
	issue := testIssue(t, 5, domain.IssueStateResolved, "bug", "see #7 and #8")
	issue.ClosedByMergeRequest = 2
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "proj"), int64(5)).Return(ports.IssueDetail{
		Issue: issue,
		References: []ports.IssueReference{
			{Number: 2, Title: title, State: domain.MRStateMerged, Closes: true},
			{Number: 3, Title: title, State: domain.MRStateOpen},
		},
	}, nil)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, repoName(t, "proj"), int64(7)).Return(domain.NumberMergeRequest, nil)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, repoName(t, "proj"), int64(8)).Return(domain.NumberNone, nil)

	rec := r.do("GET", "/proj/issues/5", false, nil)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	body := rec.Body.String()
	assert.Contains(t, body, "resolved by")
	assert.Contains(t, body, `href="/proj/merge-requests/2"`)
	assert.Contains(t, body, ">!2<")
	assert.Contains(t, body, ">!3<")
	assert.Contains(t, body, `id="r-refs"`)
	assert.Contains(t, body, "resolves")
	assert.Contains(t, body, "fix &lt;b&gt;it&lt;/b&gt;")
	assert.Contains(t, body, `href="/proj/merge-requests/7"`, "#7 in the body")
	assert.Contains(t, body, `title="merge request 7"`)
	assert.NotContains(t, body, `/issues/8"`)
}

func TestIssueShowWithoutReferences(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesPublic, false)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(5)).Return(ports.IssueDetail{
		Issue: testIssue(t, 5, domain.IssueStateOpen, "bug", ""),
	}, nil)
	body := r.do("GET", "/proj/issues/5", false, nil).Body.String()
	assert.NotContains(t, body, "r-refs")
	assert.NotContains(t, body, `<aside class="rail"`)
	assert.Contains(t, body, `class="mr-card issue-card"`)
	assert.NotContains(t, body, "resolved by")
}

func TestIssueResolvedList(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	for _, token := range []string{"", "next"} {
		r.issues.EXPECT().List(mock.Anything, mock.Anything, repoName(t, "proj"), ports.ListIssuesParams{State: domain.IssueStateResolved, PageSize: pageSize, PageToken: token}).Return(ports.IssuePage{Issues: []domain.Issue{testIssue(t, 5, domain.IssueStateResolved, "fixed", "")}, NextPageToken: "next"}, nil)
		path := "/proj/issues?state=resolved"
		if token != "" {
			path += "&page=" + token
		}
		rec := r.do("GET", path, false, nil)
		require.Equal(t, 200, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `href="/proj/issues?state=resolved" aria-current="page"`)
		assert.Contains(t, body, `data-state="resolved"`)
		assert.Contains(t, body, `href="/proj/issues?page=next&amp;state=resolved"`)
	}
}

func TestIssueResolvedTimeline(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesOwner, false)
	at := time.Date(2026, 1, 2, 12, 0, 0, 123, time.UTC)
	issue := testIssue(t, 5, domain.IssueStateResolved, "fixed", "")
	issue.ClosedByMergeRequest = 12
	text, err := domain.ParseIssueBody("comment between events")
	require.NoError(t, err)
	title, err := domain.ParseMRTitle("Fix login")
	require.NoError(t, err)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything, int64(5)).Return(ports.IssueDetail{
		Issue:    issue,
		Comments: []domain.IssueComment{{ID: 7, Author: "owner", Text: text, CreatedAt: at}},
		Events: []ports.IssueEventDetail{
			{Event: domain.IssueEvent{ID: 1, Kind: domain.IssueEventReferenced, MergeRequest: 12, Actor: "owner", CreatedAt: at.Add(-time.Second)}, MergeRequestTitle: title},
			{Event: domain.IssueEvent{ID: 2, Kind: domain.IssueEventResolved, MergeRequest: 12, Actor: "owner", CreatedAt: at}, MergeRequestTitle: title},
		},
	}, nil)
	for _, owner := range []bool{false, true} {
		rec := r.do("GET", "/proj/issues/5", owner, nil)
		require.Equal(t, 200, rec.Code)
		body := rec.Body.String()
		assert.Contains(t, body, `data-state="resolved"`)
		assert.Contains(t, body, "resolved by")
		assert.Contains(t, body, "!12 Fix login")
		assert.Contains(t, body, `datetime="2026-01-02T12:00:00Z"`)
		e1, c7, e2 := strings.Index(body, `id="e1"`), strings.Index(body, `id="c7"`), strings.Index(body, `id="e2"`)
		require.NotEqual(t, -1, e1, "the reference event is present")
		require.NotEqual(t, -1, c7, "the comment is present")
		require.NotEqual(t, -1, e2, "the resolution event is present")
		assert.Less(t, e1, c7)
		assert.Less(t, c7, e2, "comment precedes event on exact timestamp tie")
		assert.NotContains(t, body, `/5/resolve`)
		assert.NotContains(t, body, `/5/close`)
		if owner {
			assert.Contains(t, body, `action="/proj/issues/5/reopen"`)
		} else {
			assert.NotContains(t, body, `/5/reopen`)
		}
	}
}

func TestIssueHistoryEventKinds(t *testing.T) {
	t.Parallel()
	s := &Server{cfg: Config{Now: time.Now}}
	for _, tc := range []struct {
		kind   domain.IssueEventKind
		mr     int64
		closes bool
		text   string
	}{
		{domain.IssueEventReferenced, 12, false, "referenced this in"},
		{domain.IssueEventReferenced, 12, true, "will resolve this in"},
		{domain.IssueEventClosed, 0, false, "closed this"},
		{domain.IssueEventReopened, 0, false, "reopened this"},
		{domain.IssueEventResolved, 0, false, "resolved this"},
		{domain.IssueEventResolved, 12, false, "resolved this with"},
	} {
		items := s.issueTimeline("proj", nil, []ports.IssueEventDetail{{Event: domain.IssueEvent{ID: 1, Kind: tc.kind, MergeRequest: tc.mr, Closes: tc.closes, Actor: "owner", CreatedAt: time.Now()}}}, false)
		require.Len(t, items, 1)
		body := renderToString(t, issueTimeline(items))
		assert.Contains(t, body, "owner "+tc.text)
		assert.Contains(t, body, `data-kind="`+string(tc.kind)+`"`)
		assert.Contains(t, body, `<ol class="timeline" aria-label="Conversation history">`)
		if tc.mr != 0 {
			assert.Contains(t, body, `href="/proj/merge-requests/12">!12</a>`)
		} else {
			assert.NotContains(t, body, `/merge-requests/`)
		}
	}
}

func TestEditedIssueHistoryEscapesActor(t *testing.T) {
	s := &Server{cfg: Config{Now: time.Now}}
	items := s.issueTimeline("proj", nil, []ports.IssueEventDetail{{Event: domain.IssueEvent{Kind: domain.IssueEventEdited, Actor: "ci <script>alert(1)</script>", ChangedFields: []string{"title", "body"}, CreatedAt: time.Now()}}}, false)
	body := renderToString(t, issueTimeline(items))
	assert.Contains(t, body, "ci &lt;script&gt;alert(1)&lt;/script&gt; edited title and body")
	assert.NotContains(t, body, "<script>")
}

func TestIssueCommentsShareReferenceCache(t *testing.T) {
	t.Parallel()
	r := newIssueRig(t, domain.IssuesPublic, true)
	text, err := domain.ParseIssueBody("see #7")
	require.NoError(t, err)
	r.issues.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "proj"), int64(5)).Return(ports.IssueDetail{
		Issue:    testIssue(t, 5, domain.IssueStateOpen, "bug", ""),
		Comments: []domain.IssueComment{{ID: 1, Text: text}, {ID: 2, Text: text}},
	}, nil)
	r.nums.EXPECT().Kind(mock.Anything, mock.Anything, repoName(t, "proj"), int64(7)).Return(domain.NumberIssue, nil).Once()
	rec := r.do("GET", "/proj/issues/5", false, nil)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, 2, strings.Count(rec.Body.String(), `href="/proj/issues/7"`))
}

func TestIssueAsyncActions(t *testing.T) {
	for _, op := range []string{"comments", "close", "reopen"} {
		for _, hx := range []bool{false, true} {
			t.Run(op+"/hx="+boolText(hx), func(t *testing.T) {
				rig := newIssueRig(t, domain.IssuesOwner, false)
				i := testIssue(t, 3, domain.IssueStateOpen, "a title", "")
				text, err := domain.ParseIssueBody("hello & <script>unsafe</script>")
				require.NoError(t, err)
				c := domain.IssueComment{ID: 7, Text: text, Author: "owner"}
				switch op {
				case "comments":
					rig.issues.EXPECT().AddComment(mock.Anything, mock.Anything, repoName(t, "proj"), int64(3), text.String()).Return(c, nil).Once()
					if hx {
						rig.issues.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "proj"), int64(3)).Return(ports.IssueDetail{Issue: i, Comments: []domain.IssueComment{c}}, nil).Once()
					}
				case "close":
					i.State = domain.IssueStateClosed
					rig.issues.EXPECT().Close(mock.Anything, mock.Anything, repoName(t, "proj"), int64(3)).Return(i, nil).Once()
				case "reopen":
					rig.issues.EXPECT().Reopen(mock.Anything, mock.Anything, repoName(t, "proj"), int64(3)).Return(i, nil).Once()
				}
				req := httptest.NewRequest(http.MethodPost, "/proj/issues/3/"+op, strings.NewReader(url.Values{"text": {text.String()}}.Encode()))
				req.Header.Set("Origin", testPublicURL)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
				if hx {
					req.Header.Set("HX-Request", "true")
				}
				w := httptest.NewRecorder()
				rig.srv.ServeHTTP(w, req)
				if !hx {
					assert.Equal(t, http.StatusSeeOther, w.Code)
					to := "/proj/issues/3"
					if op == "comments" {
						to += "#c7"
					}
					assert.Equal(t, to, w.Header().Get("Location"))
					return
				}
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				assert.Empty(t, w.Header().Get("Location"))
				body := w.Body.String()
				assert.NotContains(t, body, "<html")
				assert.Contains(t, body, `id="action-status"`)
				if op == "comments" {
					assert.Contains(t, body, `hx-target="#issue-timeline" hx-swap="beforeend"`)
					assert.Contains(t, body, `id="c7"`)
					assert.Contains(t, body, "hello &amp;")
					assert.NotContains(t, body, "<script>")
					assert.Contains(t, body, `id="issue-comment-count" class="count" hx-swap-oob="true">1</span>`)
					assert.Contains(t, body, `hx-target="#form-cf-general" hx-swap="outerHTML"`)
					assert.Contains(t, body, `hx-post="/proj/issues/3/comments"`)
					assert.Contains(t, body, `></textarea>`)
					assert.NotContains(t, body, `name="thread"`)
				} else {
					assert.Contains(t, body, `id="issue-state"`)
					assert.Contains(t, body, `data-state="`+string(i.State)+`" hx-swap-oob="outerMorph"`)
					assert.Contains(t, body, `id="issue-actions" hx-swap-oob="outerMorph"`)
					next := "close"
					if op == "close" {
						next = "reopen"
					}
					assert.Contains(t, body, `hx-post="/proj/issues/3/`+next+`"`)
					assert.NotContains(t, body, "textarea")
				}
			})
		}
	}
}

func TestIssueAsyncFailure(t *testing.T) {
	rig := newIssueRig(t, domain.IssuesOwner, false)
	rig.issues.EXPECT().Close(mock.Anything, mock.Anything, repoName(t, "proj"), int64(3)).Return(domain.Issue{}, domain.ErrNotFound).Once()
	req := httptest.NewRequest(http.MethodPost, "/proj/issues/3/close", nil)
	req.Header.Set("Origin", testPublicURL)
	req.Header.Set("HX-Request", "true")
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
	w := httptest.NewRecorder()
	rig.srv.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), `id="action-status"`)
	assert.NotContains(t, w.Body.String(), "<html")
}

func TestIssuesTabCount(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  domain.IssuesMode
		count int
		err   error
		want  string
	}{
		{"open", domain.IssuesOwner, 7, nil, "7"},
		{"zero", domain.IssuesOwner, 0, nil, ""},
		{"error", domain.IssuesPublic, 0, domain.ErrNotFound, ""},
		{"off", domain.IssuesOff, 0, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := mocks.NewIssueService(t)
			repo := issueRepoView(t, tc.mode)
			if tc.mode != domain.IssuesOff {
				svc.EXPECT().CountOpen(mock.Anything, domain.Anonymous(), repo.Name).Return(tc.count, tc.err).Once()
			}
			s := newTestServer(t, Config{Issues: svc, Repos: reposServing(t, repo), Browse: mocks.NewBrowseService(t)})
			layout := s.repoLayout(t.Context(), &repoData{repo: repo}, "issues")
			found := false
			for _, section := range layout.Sections {
				if section.Label == "Issues" {
					found = true
					assert.Equal(t, tc.want, section.Count)
				}
			}
			assert.Equal(t, tc.mode != domain.IssuesOff, found)
		})
	}
}
