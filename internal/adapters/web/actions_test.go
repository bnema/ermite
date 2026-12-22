// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// S6: every page that streams a log through the use case names the visitor, so
// that the limit of log streams per client applies to the pages too, behind a
// trusted proxy by the address it forwards.
func TestLogPagesPassTheClientKey(t *testing.T) {
	t.Parallel()
	const jobID = "1-0-0"
	repo := repoName(t, "proj")
	job := ports.JobView{CIJob: domain.CIJob{
		ID: jobID, RunID: 1, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build",
		Phase: domain.CIPhaseEnded, Conclusion: domain.CISuccess,
	}, Lines: 1}
	want := clientlimit.Key("198.51.100.7")

	runs := mocks.NewRunService(t)
	runs.EXPECT().GetJob(mock.Anything, mock.Anything, repo, jobID, int32(0)).Return(job, nil).Maybe()
	runs.EXPECT().GetRun(mock.Anything, mock.Anything, repo, int64(1), int32(0)).Return(ports.RunDetail{
		Run: domain.CIRun{Repo: repo, ID: 1, Attempt: 1}, LatestAttempt: 1,
	}, nil).Maybe()
	runs.EXPECT().ListAnnotations(mock.Anything, mock.Anything, repo, int64(1), int32(0), jobID).Return(ports.AnnotationList{}, nil).Maybe()
	var seen []string
	runs.EXPECT().GetJobLog(mock.Anything, mock.Anything, repo, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, _ domain.Principal, _ domain.RepoName, p ports.GetJobLogParams, send func(ports.LogBatch) error) error {
			seen = append(seen, p.Client)
			return send(ports.LogBatch{Lines: []ports.JobLogLine{{Step: 1, CILogLine: domain.CILogLine{Time: time.Unix(0, 0), Text: "x"}}}})
		})

	browse := mocks.NewBrowseService(t)
	browse.EXPECT().ListRefs(mock.Anything, mock.Anything, repo, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
	srv := newTestServer(t, Config{
		Repos: reposServing(t, publicRepo(t, "proj")), Browse: browse, Runs: runs,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")},
	})
	for _, tc := range []struct {
		path  string
		hx    bool
		views int
	}{
		{path: "/proj/actions/runs/1/job/" + jobID, views: 1},
		{path: "/proj/actions/runs/1/job/" + jobID + "/raw"},
		{path: "/proj/actions/runs/1/job/" + jobID + "/stream"},
		{path: "/proj/actions/runs/1/job/" + jobID, hx: true},
	} {
		traffic := mocks.NewTrafficRecorder(t)
		srv.cfg.Traffic = traffic
		if tc.views > 0 {
			traffic.EXPECT().Hit(repo, domain.TrafficView, netip.MustParseAddr("198.51.100.7"), "", "").Times(tc.views)
		}
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.hx {
			req.Header.Set("HX-Request", "true")
		}
		req.RemoteAddr = "192.0.2.1:4000"
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, tc.path)
		// Only the full HTML job page counts, not raw/stream feeds or HX.
		traffic.AssertNumberOfCalls(t, "Hit", tc.views)
		traffic.AssertExpectations(t)
	}
	require.Len(t, seen, 3, "an HX re-read of the job page reads no log")
	for _, c := range seen {
		assert.Equal(t, want, c)
	}
}

// M4: one helper shapes the lines of the page, the raw feed and the live feed.
func TestAppendLogLine(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 12, 10, 11, 12, 0, time.UTC)
	line := func(text string, cont bool) ports.JobLogLine {
		return ports.JobLogLine{Step: 2, CILogLine: domain.CILogLine{Time: at, Text: text, Continued: cont}}
	}
	var out []LogLineView
	out = appendLogLine(out, 10, line("##[group]Run make", false))
	out = appendLogLine(out, 11, line("plain <b>", false))
	out = appendLogLine(out, 12, line("##[error]Process completed with exit code 1.", false))
	out = appendLogLine(out, 13, line("##[endgroup]", false))
	require.Len(t, out, 4)
	assert.True(t, out[0].Group)
	assert.Equal(t, "Run make", out[0].Text, "the marker is structure, not text")
	assert.EqualValues(t, 10, out[0].N)
	assert.Equal(t, "10:11:12", out[0].Time)
	assert.EqualValues(t, 2, out[0].Step)
	assert.False(t, out[1].Group || out[1].Error || out[1].End)
	assert.True(t, out[2].Error)
	assert.Equal(t, "Process completed with exit code 1.", out[2].Text)
	assert.True(t, out[3].End)

	// A cut line comes back as one line, with the number of its first piece.
	var cut []LogLineView
	cut = appendLogLine(cut, 20, line("first half, ", false))
	cut = appendLogLine(cut, 21, line("second half", true))
	require.Len(t, cut, 1)
	assert.Equal(t, "first half, second half", cut[0].Text)
	assert.EqualValues(t, 20, cut[0].N)

	// A piece that opens a batch has no line before it here: it stays, marked,
	// for the page to join to the line it already holds.
	open := appendLogLine(nil, 30, line("rest", true))
	require.Len(t, open, 1)
	assert.True(t, open[0].Continued)

	// Invisible characters of the runner's text are shown, never applied.
	hidden := appendLogLine(nil, 40, line("a\u202eb", false))
	assert.NotContains(t, hidden[0].Text, "\u202e")
}

// A dependency run is started again from the Inbox: its page offers Cancel while
// it is going and no re-run once it ended, where a workflow run offers both.
func TestRunPageOffersNoRerunOnDependencyRuns(t *testing.T) {
	t.Parallel()
	repo := publicRepo(t, "proj")
	for _, tc := range []struct {
		name       string
		event      string
		status     domain.CIStatus
		wantCancel bool
		wantRerun  bool
	}{
		{"dependency run going", domain.CIEventDependencies, domain.CIInProgress, true, false},
		{"dependency run failed", domain.CIEventDependencies, domain.CICompleted, false, false},
		{"workflow run failed", "push", domain.CICompleted, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runs := mocks.NewRunService(t)
			runs.EXPECT().GetRun(mock.Anything, mock.Anything, repo.Name, int64(1), int32(0)).Return(ports.RunDetail{
				Run:           domain.CIRun{ID: 1, Repo: repo.Name, Attempt: 1, Event: tc.event, Status: tc.status},
				LatestAttempt: 1,
				Jobs:          []ports.JobView{{CIJob: domain.CIJob{Conclusion: domain.CIFailure}}},
			}, nil)
			runs.EXPECT().ListAnnotations(mock.Anything, mock.Anything, repo.Name, int64(1), int32(1), "").Return(ports.AnnotationList{}, nil)
			s := &Server{cfg: Config{Runs: runs, Now: time.Now}}
			p, err := s.runPage(withOwner(t.Context()), &repoData{repo: repo}, 1, 0)
			require.NoError(t, err)
			assert.Equal(t, tc.wantCancel, p.CancelAction != "")
			assert.Equal(t, tc.wantRerun, p.RerunAction != "")
			assert.Equal(t, tc.wantRerun, p.RerunFailedAction != "")
			assert.Equal(t, tc.wantRerun, p.CanRerunFailed)
		})
	}
}

func TestRunActionsProgressive(t *testing.T) {
	for _, op := range []string{"cancel", "rerun", "rerun-failed"} {
		for _, hx := range []bool{false, true} {
			t.Run(op+"/hx="+boolText(hx), func(t *testing.T) {
				repo := repoName(t, "proj")
				runs := mocks.NewRunService(t)
				if op == "cancel" {
					runs.EXPECT().CancelRun(mock.Anything, mock.Anything, repo, int64(1)).Return(domain.CIRun{}, nil).Once()
				} else {
					runs.EXPECT().RerunRun(mock.Anything, mock.Anything, repo, int64(1), op == "rerun-failed").Return(domain.CIRun{}, nil).Once()
				}
				if hx {
					status := domain.CIInProgress
					if op == "cancel" {
						status = domain.CICompleted
					}
					runs.EXPECT().GetRun(mock.Anything, mock.Anything, repo, int64(1), int32(0)).Return(ports.RunDetail{Run: domain.CIRun{ID: 1, Repo: repo, Attempt: 1, Status: status}, LatestAttempt: 1, Jobs: []ports.JobView{{CIJob: domain.CIJob{ID: "build", Conclusion: domain.CIFailure}}}}, nil).Once()
					runs.EXPECT().ListAnnotations(mock.Anything, mock.Anything, repo, int64(1), int32(1), "").Return(ports.AnnotationList{}, nil).Once()
					runs.EXPECT().DisabledWorkflows(mock.Anything, mock.Anything, repo).Return(nil, nil).Once()
				}
				browse := mocks.NewBrowseService(t)
				browse.EXPECT().ListRefs(mock.Anything, mock.Anything, repo, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
				srv := newTestServer(t, Config{Repos: reposServing(t, publicRepo(t, "proj")), Browse: browse, Runs: runs, Sessions: newSessions(t, "tok"), Limiter: &countingLimiter{}})
				req := httptest.NewRequest(http.MethodPost, "/proj/actions/runs/1/"+op, nil)
				req.Header.Set("Origin", testPublicURL)
				req.AddCookie(&http.Cookie{Name: CookieName, Value: "tok"})
				if hx {
					req.Header.Set("HX-Request", "true")
				}
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, req)
				if !hx {
					assert.Equal(t, http.StatusSeeOther, w.Code)
					assert.Equal(t, "/proj/actions/runs/1", w.Header().Get("Location"))
					return
				}
				assert.Equal(t, http.StatusOK, w.Code)
				assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
				assert.Empty(t, w.Header().Get("Location"))
				body := w.Body.String()
				assert.Contains(t, body, `id="run-body" data-live-region hx-swap-oob="outerMorph"`)
				assert.Contains(t, body, `id="run-actions" hx-swap-oob="outerMorph"`)
				assert.Contains(t, body, `id="action-status"`)
				assert.NotContains(t, body, "<html")
				assert.NotContains(t, body, "sse-connect")
				if op == "cancel" {
					assert.Contains(t, body, `hx-post="/proj/actions/runs/1/rerun"`)
				} else {
					assert.Contains(t, body, `hx-post="/proj/actions/runs/1/cancel"`)
				}
			})
		}
	}
}

func TestRerunRefreshesAttemptAndOutputs(t *testing.T) {
	repo := repoName(t, "proj")
	runs := mocks.NewRunService(t)
	detail := func(attempt int32) ports.RunDetail {
		status := domain.CICompleted
		if attempt == 2 {
			status = domain.CIQueued
		}
		return ports.RunDetail{Run: domain.CIRun{ID: 1, Repo: repo, Attempt: attempt, Status: status}, LatestAttempt: attempt}
	}
	runs.EXPECT().GetRun(mock.Anything, mock.Anything, repo, int64(1), int32(0)).Return(detail(1), nil).Once()
	runs.EXPECT().GetRun(mock.Anything, mock.Anything, repo, int64(1), int32(0)).Return(detail(2), nil).Once()
	runs.EXPECT().ListAnnotations(mock.Anything, mock.Anything, repo, int64(1), mock.Anything, "").Return(ports.AnnotationList{}, nil)
	runs.EXPECT().RerunRun(mock.Anything, mock.Anything, repo, int64(1), false).Return(detail(2).Run, nil).Once()
	runs.EXPECT().DisabledWorkflows(mock.Anything, mock.Anything, repo).Return([]string{""}, nil).Once()
	arts := mocks.NewArtifactService(t)
	arts.EXPECT().ListArtifacts(mock.Anything, mock.Anything, repo, int64(1)).Return(ports.ArtifactList{}, nil).Once()
	browse := mocks.NewBrowseService(t)
	browse.EXPECT().ListRefs(mock.Anything, mock.Anything, repo, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
	s := newTestServer(t, Config{Repos: reposServing(t, publicRepo(t, "proj")), Browse: browse, Runs: runs, Artifacts: arts})
	p, err := s.runPage(withOwner(t.Context()), &repoData{repo: publicRepo(t, "proj")}, 1, 0)
	require.NoError(t, err)
	p.Artifacts = &ArtifactsView{Rows: []ArtifactRow{{ID: "artifact-7", Name: "old artifact"}}}
	p.Summaries = []JobSummaries{{Job: "old summary job"}}
	old := renderToString(t, RunDetail(Layout{HasRail: true}, p))
	assert.Contains(t, old, "1 of 1")
	assert.Contains(t, old, "old artifact")
	assert.Contains(t, old, "old summary job")
	assert.Contains(t, old, `<div id="run-outputs" data-live-region data-live-key="1">`)
	r := httptest.NewRequest(http.MethodPost, "/proj/actions/runs/1/rerun", nil)
	r.SetPathValue("repo", "proj")
	r.SetPathValue("id", "1")
	r.Header.Set("HX-Request", "true")
	r = r.WithContext(withOwner(r.Context()))
	w := httptest.NewRecorder()
	s.action(actionsBack, s.runRerun(false))(w, r)
	require.Equal(t, http.StatusOK, w.Code)
	body := w.Body.String()
	assert.Contains(t, body, `id="run-metadata" aria-labelledby="r-run" hx-swap-oob="outerMorph"`)
	assert.Contains(t, body, "2 of 2")
	assert.Contains(t, body, "queued")
	assert.Contains(t, body, `href="/proj/actions/runs/1?attempt=1"`)
	assert.Contains(t, body, `aria-current="page">attempt 2</span>`)
	assert.Contains(t, body, `<div id="run-outputs" data-live-region data-live-key="2" hx-swap-oob="outerHTML"></div>`)
	assert.Contains(t, body, "this workflow is disabled", "the reply keeps the note of the run body")
	assert.NotContains(t, body, "old artifact")
	assert.NotContains(t, body, "old summary job")
}
