// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestFormatEvent(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "event: home-list\nid: b-1\ndata: <tr id=\"x\">\ndata:   <td>1</td>\ndata: </tr>\n\n",
		formatEvent("b-1", "home-list", "<tr id=\"x\">\n  <td>1</td>\n</tr>", true), "one data line per line")
	assert.Equal(t, "event: gap\ndata: gap\n\n", formatEvent("", "gap", "gap", true))
	assert.Equal(t, "id: b-2\n\n", formatEvent("b-2", "", "", false), "an id alone")
	assert.Equal(t, "event: e\ndata: a\ndata: b\ndata: c\n\n", formatEvent("", "e", "a\r\nb\rc", true), "no line break escapes the field")
	assert.Equal(t, "event: e\ndata: \n\n", formatEvent("", "e", "", true))
}

func TestParseTopic(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{"home": "", "owner": "", "repo:x": "x", "repo:a.b-c": "a.b-c"} {
		repo, ok := parseTopic(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, repo, in)
	}
	for _, in := range []string{"", "repo:", "other", "home,repo:x", "Repo:x", "repo"} {
		_, ok := parseTopic(in)
		assert.False(t, ok, in)
	}
}

func TestLiveURL(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/-/events?topic=home", liveURL("home", ""))
	assert.Equal(t, "/-/events?topic=repo%3Ax&view=refs", liveURL("repo:x", "view=refs"))
}

// watchProbe drives the generated EventService mock: what the watch does, and
// a record of the principal and the parameters of the watches it was asked for.
type watchProbe struct {
	err     error
	events  []ports.WatchEvent
	opened  atomic.Int32
	closed  atomic.Int32
	resume  atomic.Value // string: ResumeAfter of the last watch
	topics  atomic.Value // []string: Topics of the last watch
	client  atomic.Value // string: Client of the last watch
	who     atomic.Value // domain.Principal: caller of the last watch
	release chan struct{}
	push    chan ports.WatchEvent // events sent on demand, after the fixed ones
}

// service is the EventService the web watches: the mock, answering with the
// probe.
func (f *watchProbe) service(t testing.TB) *mocks.EventService {
	t.Helper()
	m := mocks.NewEventService(t)
	m.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(f.run).Maybe()
	return m
}

func (f *watchProbe) run(ctx context.Context, p domain.Principal, params ports.WatchParams, send func(ports.WatchEvent) error) error {
	f.opened.Add(1)
	defer f.closed.Add(1)
	f.resume.Store(params.ResumeAfter)
	f.topics.Store(params.Topics)
	f.client.Store(params.Client)
	f.who.Store(p)
	if f.err != nil {
		return f.err
	}
	if params.Ready != nil {
		params.Ready()
	}
	for _, ev := range f.events {
		if err := send(ev); err != nil {
			return err
		}
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-f.release:
			return nil
		case ev := <-f.push:
			if err := send(ev); err != nil {
				return err
			}
		}
	}
}

// eventsServer serves the web on a fake EventService, with a write timeout
// shorter than the heartbeat, like a server that sets one.
func eventsServer(t *testing.T, f *watchProbe, beat time.Duration, writeTimeout time.Duration) *httptest.Server {
	t.Helper()
	return eventsServerWith(t, f, beat, writeTimeout, nil)
}

// eventsServerWith is eventsServer with sessions, when sess is not nil.
func eventsServerWith(t *testing.T, f *watchProbe, beat time.Duration, writeTimeout time.Duration, sess ports.WebSessionService) *httptest.Server {
	t.Helper()
	srv := newTestServer(t, Config{
		Repos:     reposServing(t, publicRepo(t, "x")),
		Browse:    mocks.NewBrowseService(t),
		Events:    f.service(t),
		Heartbeat: beat, Sessions: sess, Limiter: limiterFor(sess),
	})
	ts := httptest.NewUnstartedServer(srv)
	ts.Config.WriteTimeout = writeTimeout
	ts.Start()
	t.Cleanup(ts.Close)
	return ts
}

func open(t *testing.T, ts *httptest.Server, query string, hdr map[string]string) (*http.Response, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/-/events?"+query, nil)
	require.NoError(t, err)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	t.Cleanup(func() { cancel(); _ = resp.Body.Close() })
	return resp, cancel
}

// An idle stream gets a comment every heartbeat, and the write timeout of the
// server does not end it.
func TestEventsHeartbeatSurvivesWriteTimeout(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	ts := eventsServer(t, f, 40*time.Millisecond, 100*time.Millisecond)
	resp, cancel := open(t, ts, "topic=home", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "text/event-stream", resp.Header.Get("Content-Type"))

	sc := bufio.NewScanner(resp.Body)
	beats := 0
	deadline := time.AfterFunc(5*time.Second, cancel)
	defer deadline.Stop()
	start := time.Now()
	for sc.Scan() && beats < 8 {
		if strings.HasPrefix(sc.Text(), ": heartbeat") {
			beats++
		}
	}
	assert.Equal(t, 8, beats)
	assert.Greater(t, time.Since(start), 250*time.Millisecond, "the stream outlived the 100 ms write timeout")
}

// The id of the event, its name and the lines of its data come through; the
// Last-Event-ID header is the resume point; a Gap becomes a gap event.
func TestEventsStreamsEventsAndResumes(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{}), events: []ports.WatchEvent{
		{ID: "b-7", Event: domain.PushEvent{Repo: repoName(t, "x")}},
		{Gap: true},
	}}
	ts := eventsServer(t, f, time.Hour, 0)
	resp, _ := open(t, ts, "topic=repo:x&view=summary", map[string]string{"Last-Event-ID": "b-6"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	sc := bufio.NewScanner(resp.Body)
	var lines []string
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if sc.Text() == "data: gap" {
			break
		}
	}
	assert.Contains(t, lines, "id: b-7", "an event with nothing to show keeps its id")
	assert.Contains(t, lines, "event: gap")
	assert.Equal(t, "b-6", f.resume.Load())
	assert.Equal(t, []string{"repo:x"}, f.topics.Load())
	assert.Equal(t, domain.Anonymous(), f.who.Load(), "a visitor watches as anonymous")
	assert.NotEmpty(t, f.client.Load(), "the watch is attributed to the address of the visitor")
}

// Too many watchers is a 503 the browser can retry, not a stream; what the
// watch is refused for decides the status.
func TestEventsRefusals(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		err        error
		want       int
		retryAfter bool
	}{
		{"resource exhausted", fmt.Errorf("%w: too many watchers", domain.ErrResourceExhausted), http.StatusServiceUnavailable, true},
		{"not found", domain.ErrNotFound, http.StatusNotFound, false},
		{"invalid", domain.ErrInvalid, http.StatusNotFound, false},
		{"unauthenticated", domain.ErrUnauthenticated, http.StatusUnauthorized, false},
		{"internal", errors.New("boom"), http.StatusInternalServerError, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ts := eventsServer(t, &watchProbe{err: tt.err}, time.Hour, 0)
			resp, _ := open(t, ts, "topic=home", nil)
			assert.Equal(t, tt.want, resp.StatusCode)
			assert.Equal(t, tt.retryAfter, resp.Header.Get("Retry-After") != "")
			assert.NotContains(t, resp.Header.Get("Content-Type"), "event-stream")
			assert.Equal(t, "no-store", resp.Header.Get("Cache-Control"))
		})
	}
}

// A panic in the watch runs outside the handler goroutine, where net/http
// would not recover it: it ends the stream with a 500 instead of the process.
func TestEventsWatchPanicIsAnError(t *testing.T) {
	t.Parallel()
	m := mocks.NewEventService(t)
	m.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(context.Context, domain.Principal, ports.WatchParams, func(ports.WatchEvent) error) error {
			panic("boom")
		})
	ts := httptest.NewServer(newTestServer(t, Config{
		Repos:  reposServing(t, publicRepo(t, "x")),
		Browse: mocks.NewBrowseService(t),
		Events: m,
	}))
	t.Cleanup(ts.Close)
	resp, _ := open(t, ts, "topic=home", nil)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

// The topic of a repository the visitor cannot see is refused before any
// watch is opened: a private repository is a missing one.
func TestEventsPrivateRepositoryTopic(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	srv := newTestServer(t, Config{
		Repos: reposServing(t, publicRepo(t, "pub")), Browse: mocks.NewBrowseService(t), Events: f.service(t),
	})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	for _, query := range []string{"topic=repo:secret", "topic=repo:Bad"} {
		resp, _ := open(t, ts, query, nil)
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, query)
	}
	assert.Zero(t, f.opened.Load(), "no watch was opened for them")
}

// The owner's stream is the owner's: the watch is opened as the owner.
func TestEventsOwnerWatchesAsOwner(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	sess, _ := newRevocable(t, "tok")
	ts := eventsServerWith(t, f, time.Hour, 0, sess)
	resp, _ := open(t, ts, "topic=home", map[string]string{"Cookie": CookieName + "=tok"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, domain.Owner(), f.who.Load())
}

// The handler returns, and the watch it opened ends, when the visitor goes
// away or the API ends the stream.
func TestEventsNoLeak(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	ts := eventsServer(t, f, time.Hour, 0)

	resp, cancel := open(t, ts, "topic=home", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Eventually(t, func() bool { return f.opened.Load() == 1 }, 5*time.Second, time.Millisecond)
	cancel()
	require.Eventually(t, func() bool { return f.closed.Load() == 1 }, 5*time.Second, time.Millisecond, "the visitor left")

	resp, _ = open(t, ts, "topic=home", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Eventually(t, func() bool { return f.opened.Load() == 2 }, 5*time.Second, time.Millisecond)
	close(f.release) // the API ends the stream (shutdown)
	done := make(chan struct{})
	go func() { _, _ = bufio.NewReader(resp.Body).ReadString(0); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end with the API's")
	}
	require.Eventually(t, func() bool { return f.closed.Load() == 2 }, 5*time.Second, time.Millisecond)
}

func TestEventsOffWithoutEventService(t *testing.T) {
	t.Parallel()
	srv := newTestServer(t, Config{Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t)})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/-/events?topic=home", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

// A change of the repository (its default branch, say) makes the summary,
// commits and refs pages refresh in place; a repository that is no longer
// visible reloads all of them.
func TestRepoUpdatedOnSummaryCommitsAndRefs(t *testing.T) {
	t.Parallel()
	ev := ports.WatchEvent{Event: domain.RepoUpdated{Repo: repoName(t, "x")}}
	for _, tt := range []struct {
		name  string
		repos []ports.RepoView
		want  map[string][]fragment
	}{
		{"visible", []ports.RepoView{publicRepo(t, "x")}, map[string][]fragment{"summary": refresh, "commits": refresh, "refs": refresh}},
		{"no longer visible", nil, map[string][]fragment{"summary": gap, "commits": gap, "refs": gap}},
	} {
		srv := newTestServer(t, Config{Repos: reposServing(t, tt.repos...), Browse: mocks.NewBrowseService(t)})
		for view, want := range tt.want {
			got, err := (&liveStream{s: srv, repo: "x", view: view}).render(t.Context(), ev)
			require.NoError(t, err, "%s %s", tt.name, view)
			assert.Equal(t, want, got, "%s %s", tt.name, view)
		}
	}
}

// A run or job event refreshes the list of runs and the page of that run; the
// page of another run gets nothing. A job page follows its job only, and no
// view follows a push.
func TestCIViewEvents(t *testing.T) {
	t.Parallel()
	repo := repoName(t, "x")
	srv := newTestServer(t, Config{Repos: reposServing(t, publicRepo(t, "x")), Browse: mocks.NewBrowseService(t), Runs: mocks.NewRunService(t)})
	gone := newTestServer(t, Config{Repos: reposServing(t), Browse: mocks.NewBrowseService(t)})
	for _, tt := range []struct {
		name  string
		srv   *Server
		event domain.Event
		list  []fragment
		run   []fragment
		job   []fragment
	}{
		{"this run", srv, domain.RunUpdated{Run: domain.CIRun{Repo: repo, ID: 1}}, refresh, refresh, nil},
		{"other run", srv, domain.RunUpdated{Run: domain.CIRun{Repo: repo, ID: 2}}, refresh, nil, nil},
		{"this job", srv, domain.JobUpdated{Job: domain.CIJob{Repo: repo, RunID: 1, ID: "1-0-0"}}, nil, refresh, refresh},
		{"other job of this run", srv, domain.JobUpdated{Job: domain.CIJob{Repo: repo, RunID: 1, ID: "1-1-0"}}, nil, refresh, nil},
		{"job of another run", srv, domain.JobUpdated{Job: domain.CIJob{Repo: repo, RunID: 2, ID: "2-0-0"}}, nil, nil, nil},
		{"push", srv, domain.PushEvent{Repo: repo}, nil, nil, nil},
		{"tab count", srv, domain.IssueOpened{}, refresh, refresh, refresh},
		{"repository updated", srv, domain.RepoUpdated{Repo: repo}, refresh, refresh, refresh},
		{"repository hidden", gone, domain.RepoUpdated{Repo: repo}, gap, gap, gap},
	} {
		for view, want := range map[string][]fragment{"actions": tt.list, "run": tt.run, "job": tt.job} {
			got, err := (&liveStream{s: tt.srv, repo: "x", view: view, n: "1", job: "1-0-0"}).render(t.Context(), ports.WatchEvent{Event: tt.event})
			require.NoError(t, err, "%s %s", tt.name, view)
			assert.Equal(t, want, got, "%s %s", tt.name, view)
		}
	}
}

func limiterFor(sess ports.WebSessionService) ports.FailureLimiter {
	if sess == nil {
		return nil
	}
	return &countingLimiter{}
}

// newRevocable is a ports.WebSessionService whose one session ends when the test sets
// ended, like SignOutEverywhere does.
func newRevocable(t *testing.T, valid string) (*mocks.WebSessionService, *atomic.Bool) {
	t.Helper()
	var ended atomic.Bool
	return newVerifier(t, valid, func(tok string) (bool, error) { return tok == valid && !ended.Load(), nil }), &ended
}

// GO-002: the stream of the owner is checked before each event is sent, not
// only on the heartbeat: after the session ended, the next event is not sent
// and the stream ends.
func TestEventsOwnerStreamEndsBeforeNextEvent(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{}), push: make(chan ports.WatchEvent)}
	sess, ended := newRevocable(t, "tok")
	ts := eventsServerWith(t, f, time.Hour, 0, sess) // no heartbeat in the test
	resp, cancel := open(t, ts, "topic=home", map[string]string{"Cookie": CookieName + "=tok"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, resp.Header.Get("Cache-Control"), "private")
	// Without the check the stream would stay open: bound the read.
	defer time.AfterFunc(5*time.Second, cancel).Stop()
	rd := bufio.NewReader(resp.Body)

	line := func() string {
		s, err := rd.ReadString('\n')
		if err != nil {
			return "EOF"
		}
		return strings.TrimRight(s, "\n")
	}
	// The stream is up; a first event goes through while the session lives.
	require.Equal(t, ": connected", line())
	line()
	f.push <- ports.WatchEvent{ID: "b-1", Gap: true}
	var seen []string
	for l := line(); l != "data: gap"; l = line() {
		seen = append(seen, l)
		require.NotEqual(t, "EOF", l)
	}
	assert.Contains(t, seen, "id: b-1")

	// Signed out everywhere: the next event is not sent, the stream ends.
	ended.Store(true)
	select {
	case f.push <- ports.WatchEvent{ID: "b-2", Gap: true}:
	case <-time.After(5 * time.Second):
		t.Fatal("the event was not delivered to the web")
	}
	rest, _ := io.ReadAll(rd)
	assert.NotContains(t, string(rest), "b-2", "nothing is sent after the session ended")
	require.Eventually(t, func() bool { return f.closed.Load() == 1 }, 5*time.Second, time.Millisecond, "the watch is closed")
}

// A visitor's stream does not depend on sessions: events keep flowing.
func TestEventsVisitorStreamIgnoresSessions(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{}), push: make(chan ports.WatchEvent)}
	sess, ended := newRevocable(t, "tok")
	ended.Store(true)
	ts := eventsServerWith(t, f, time.Hour, 0, sess)
	resp, _ := open(t, ts, "topic=home", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	f.push <- ports.WatchEvent{ID: "b-1", Gap: true}
	sc := bufio.NewScanner(resp.Body)
	found := false
	for sc.Scan() {
		if sc.Text() == "id: b-1" {
			found = true
			break
		}
	}
	assert.True(t, found)
}

// GO-006: a stream opened with an invalid cookie is anonymous, and its headers
// say the answer must not be stored and varies on the cookie.
func TestEventsInvalidCookieStream(t *testing.T) {
	t.Parallel()
	f := &watchProbe{release: make(chan struct{})}
	ts := eventsServerWith(t, f, time.Hour, 0, newSessions(t, "tok"))
	resp, _ := open(t, ts, "topic=home", map[string]string{"Cookie": CookieName + "=bad"})
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "no-store, no-transform", resp.Header.Get("Cache-Control"))
	assert.Contains(t, resp.Header.Values("Vary"), "Cookie")
	assert.Contains(t, resp.Header.Get("Set-Cookie"), "Max-Age=0")
}

// An issues stream on a repository with issues off, unknown or private is
// refused the same way: 404 with the same body.
func TestEventsIssuesViewsAreDeniedLikeAMissingRepo(t *testing.T) {
	t.Parallel()
	priv := mocks.NewRepoService(t)
	priv.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).Return(domain.Repo{}, domain.ErrNotFound)
	for _, view := range []string{"issues", "issue&n=1"} {
		answers := map[string]string{}
		for name, repos := range map[string]ports.RepoService{
			"off":     reposServing(t, issueRepoView(t, domain.IssuesOff)),
			"unset":   reposServing(t, issueRepoView(t, "")),
			"unknown": reposServing(t),
			"private": priv,
		} {
			f := &watchProbe{release: make(chan struct{})}
			srv := newTestServer(t, Config{Repos: repos, Browse: mocks.NewBrowseService(t), Events: f.service(t), Issues: mocks.NewIssueService(t), Heartbeat: time.Hour})
			ts := httptest.NewServer(srv)
			t.Cleanup(ts.Close)
			resp, _ := open(t, ts, "topic=repo:proj&view="+view, nil)
			body, _ := io.ReadAll(resp.Body)
			assert.Equal(t, http.StatusNotFound, resp.StatusCode, "%s %s", view, name)
			answers[name] = resp.Header.Get("Cache-Control") + "|" + string(body)
			assert.Zero(t, f.opened.Load(), "%s %s: no watch is opened", view, name)
		}
		for name, a := range answers {
			assert.Equal(t, answers["unknown"], a, "%s %s", view, name)
		}
	}
	// With issues on, the stream opens.
	f := &watchProbe{release: make(chan struct{})}
	srv := newTestServer(t, Config{Repos: reposServing(t, issueRepoView(t, domain.IssuesOwner)), Browse: mocks.NewBrowseService(t), Events: f.service(t), Issues: mocks.NewIssueService(t), Heartbeat: time.Hour})
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	resp, _ := open(t, ts, "topic=repo:proj&view=issues", nil)
	assert.Equal(t, http.StatusOK, resp.StatusCode)
}

func TestMRPushEventsKeepMergeability(t *testing.T) {
	t.Parallel()
	svc := mocks.NewMergeRequestService(t)
	svc.EXPECT().Mergeability(mock.Anything, mock.Anything, mock.Anything, int64(1)).
		Return(domain.Mergeability{State: domain.MergeabilityUpToDate}, nil).Twice()
	l := liveStream{s: &Server{cfg: Config{MergeRequests: svc}}, repo: "demo", view: "mr", n: "1", ref: "feature", target: "main"}
	ctx := context.WithValue(t.Context(), signedInKey{}, struct{}{})
	for _, ref := range []string{"feature", "main"} {
		fs, err := l.mrPushed(ctx, domain.PushEvent{Updates: []domain.RefUpdate{{Ref: "refs/heads/" + ref}}})
		require.NoError(t, err)
		if ref == "feature" {
			require.Len(t, fs, 2)
			assert.Equal(t, "mr-head", fs[0].event)
			assert.Equal(t, "event: mr-head\nid: b-1\ndata: <div id=\"mr-head\"></div>\n\n", formatEvent("b-1", fs[0].event, fs[0].html, true))
		} else {
			require.Len(t, fs, 1)
		}
		assert.Equal(t, "mr-mergeability", fs[len(fs)-1].event)
		for _, f := range fs {
			assert.NotEqual(t, "mr-notice", f.event)
		}
	}
}

func TestMRPushBothBranches(t *testing.T) {
	t.Parallel()
	for _, refs := range [][]string{{"feature", "main"}, {"main", "feature"}} {
		t.Run(strings.Join(refs, "-"), func(t *testing.T) {
			t.Parallel()
			svc := mocks.NewMergeRequestService(t)
			svc.EXPECT().Mergeability(mock.Anything, mock.Anything, mock.Anything, int64(1)).Return(domain.Mergeability{State: domain.MergeabilityUpToDate}, nil).Once()
			l := liveStream{s: &Server{cfg: Config{MergeRequests: svc}}, repo: "demo", view: "mr", n: "1", ref: "feature", target: "main"}
			ctx := context.WithValue(t.Context(), signedInKey{}, struct{}{})
			fs, err := l.mrPushed(ctx, domain.PushEvent{Updates: []domain.RefUpdate{{Ref: "refs/heads/" + refs[0]}, {Ref: "refs/heads/" + refs[1]}}})
			require.NoError(t, err)
			require.Len(t, fs, 2)
			assert.Equal(t, "mr-head", fs[0].event)
			assert.Equal(t, "mr-mergeability", fs[1].event)
		})
	}
}

func TestNonMRPushRoutingNeverEmitsMRHead(t *testing.T) {
	t.Parallel()
	l := liveStream{s: &Server{}, repo: "demo", view: "mrs", n: "1", ref: "feature", target: "main"}
	fs, err := l.render(t.Context(), ports.WatchEvent{Event: domain.PushEvent{Repo: repoName(t, "demo"), Updates: []domain.RefUpdate{{Ref: "refs/heads/feature"}}}})
	require.NoError(t, err)
	assert.Empty(t, fs)
}

// A repository watch that ends with not found after the deletion of its
// repository (the use case does so) closes the stream it already answered
// with 200: the page gets the gap of the deletion, which reloads it, then
// the end of the stream; a reconnection is a 404 that opens no watch.
func TestEventsStreamEndsAfterTheRepositoryIsDeleted(t *testing.T) {
	t.Parallel()
	m := mocks.NewEventService(t)
	m.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ domain.Principal, params ports.WatchParams, send func(ports.WatchEvent) error) error {
			params.Ready()
			if err := send(ports.WatchEvent{ID: "b-1", Event: domain.RepoDeleted{Repo: repoName(t, "x"), RepoID: "id-x"}}); err != nil {
				return err
			}
			return fmt.Errorf("%w: repository %q was deleted", domain.ErrNotFound, "x")
		}).Once()
	ts := httptest.NewServer(newTestServer(t, Config{
		Repos:  reposServing(t, publicRepo(t, "x")),
		Browse: mocks.NewBrowseService(t),
		Events: m,
	}))
	t.Cleanup(ts.Close)
	resp, _ := open(t, ts, "topic=repo:x&view=summary", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body) // ends: the handler closed the stream
	require.NoError(t, err)
	assert.Contains(t, string(body), "event: gap\nid: b-1\ndata: gap\n\n", "the gap of the deletion reloads the page")

	gone := httptest.NewServer(newTestServer(t, Config{
		Repos:  reposServing(t),
		Browse: mocks.NewBrowseService(t),
		Events: mocks.NewEventService(t), // no watch opened
	}))
	t.Cleanup(gone.Close)
	again, _ := open(t, gone, "topic=repo:x&view=summary", map[string]string{"Last-Event-ID": "b-1"})
	assert.Equal(t, http.StatusNotFound, again.StatusCode)
}

// A repository watch that ends with the bare not found after its visitor lost
// access (the use case does so after the notice of the new visibility)
// closes the stream it already answered with 200: no 500, the page gets the
// notice, then the end of the stream.
func TestEventsStreamEndsAfterAccessIsLost(t *testing.T) {
	t.Parallel()
	m := mocks.NewEventService(t)
	m.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, _ domain.Principal, params ports.WatchParams, send func(ports.WatchEvent) error) error {
			params.Ready()
			x := repoName(t, "x")
			notice := ports.WatchEvent{
				ID:    "b-1",
				Event: domain.RepoUpdated{Repo: x, RepoID: "id-x", Visibility: domain.VisibilityPrivate, Previous: domain.VisibilityPublic},
				Repo:  &ports.RepoView{Repo: domain.Repo{ID: "id-x", Name: x, Visibility: domain.VisibilityPrivate}},
			}
			if err := send(notice); err != nil {
				return err
			}
			return domain.ErrNotFound
		}).Once()
	repos := mocks.NewRepoService(t)
	repos.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "x")).Return(publicRepo(t, "x").Repo, nil).Once() // the topic
	repos.EXPECT().Get(mock.Anything, mock.Anything, repoName(t, "x")).Return(domain.Repo{}, domain.ErrNotFound).Maybe()
	ts := httptest.NewServer(newTestServer(t, Config{Repos: repos, Browse: mocks.NewBrowseService(t), Events: m}))
	t.Cleanup(ts.Close)
	resp, _ := open(t, ts, "topic=repo:x&view=summary", nil)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body) // ends: the handler closed the stream
	require.NoError(t, err)
	assert.Contains(t, string(body), "event: gap\nid: b-1\ndata: gap\n\n", "the notice reloads the page")
}
