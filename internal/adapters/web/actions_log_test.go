// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

func TestLogStreamStopsWhenOwnerSessionRevoked(t *testing.T) {
	t.Run("before sending batch", func(t *testing.T) {
		repo := publicRepo(t, "secret")
		repo.Visibility = domain.VisibilityPrivate
		runs := mocks.NewRunService(t)
		sessions, ended := newRevocable(t, "sess-1")

		jobID := domain.NewJobID(1, 0, 0)
		runs.EXPECT().GetJob(mock.Anything, mock.Anything, repo.Name, jobID, int32(0)).
			Return(ports.JobView{}, nil).Once()
		runs.EXPECT().GetJobLog(mock.Anything, mock.Anything, repo.Name, mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, _ domain.Principal, _ domain.RepoName, _ ports.GetJobLogParams, send func(ports.LogBatch) error) error {
				if err := send(ports.LogBatch{Offset: 0, Lines: []ports.JobLogLine{{CILogLine: domain.CILogLine{Text: "line-1"}}}}); err != nil {
					return err
				}
				ended.Store(true)
				return send(ports.LogBatch{Offset: 1, Lines: []ports.JobLogLine{{CILogLine: domain.CILogLine{Text: "secret-after-revoke"}}}})
			}).Once()

		browse := mocks.NewBrowseService(t)
		browse.EXPECT().ListRefs(mock.Anything, mock.Anything, repo.Name, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
		s := newTestServer(t, Config{Repos: reposServing(t, repo), Browse: browse, Runs: runs, Sessions: sessions, Limiter: limiterFor(sessions)})
		r := httptest.NewRequest(http.MethodGet, "/secret/actions/runs/1/job/"+jobID+"/stream", nil)
		r.SetPathValue("repo", "secret")
		r.SetPathValue("id", "1")
		r.SetPathValue("job", jobID)
		r.AddCookie(&http.Cookie{Name: CookieName, Value: "sess-1"})
		r = r.WithContext(withOwner(r.Context()))
		w := httptest.NewRecorder()

		s.logStream(w, r)

		require.Equal(t, http.StatusOK, w.Code)
		body := w.Body.String()
		assert.Contains(t, body, "line-1")
		assert.NotContains(t, body, "secret-after-revoke")
		assert.NotContains(t, body, "event: ci-end")
	})

	t.Run("while idle", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			repo := publicRepo(t, "secret")
			repo.Visibility = domain.VisibilityPrivate
			runs := mocks.NewRunService(t)
			sessions, ended := newRevocable(t, "sess-2")
			ended.Store(true)

			jobID := domain.NewJobID(1, 0, 0)
			runs.EXPECT().GetJob(mock.Anything, mock.Anything, repo.Name, jobID, int32(0)).
				Return(ports.JobView{}, nil).Once()
			runs.EXPECT().GetJobLog(mock.Anything, mock.Anything, repo.Name, mock.Anything, mock.Anything).
				RunAndReturn(func(ctx context.Context, _ domain.Principal, _ domain.RepoName, _ ports.GetJobLogParams, _ func(ports.LogBatch) error) error {
					<-ctx.Done()
					return nil
				}).Once()

			browse := mocks.NewBrowseService(t)
			browse.EXPECT().ListRefs(mock.Anything, mock.Anything, repo.Name, mock.Anything).Return(ports.RefPage{}, nil).Maybe()
			s := newTestServer(t, Config{Repos: reposServing(t, repo), Browse: browse, Runs: runs, Sessions: sessions, Limiter: limiterFor(sessions), Heartbeat: 5 * time.Second})
			r := httptest.NewRequest(http.MethodGet, "/secret/actions/runs/1/job/"+jobID+"/stream", nil)
			r.SetPathValue("repo", "secret")
			r.SetPathValue("id", "1")
			r.SetPathValue("job", jobID)
			r.AddCookie(&http.Cookie{Name: CookieName, Value: "sess-2"})
			r = r.WithContext(withOwner(r.Context()))
			w := httptest.NewRecorder()

			start := time.Now()
			s.logStream(w, r)
			assert.Equal(t, 5*time.Second, time.Since(start))
			assert.NotContains(t, w.Body.String(), "event: ci-end")
		})
	})
}
