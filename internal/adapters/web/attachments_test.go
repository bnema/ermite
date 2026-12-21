// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestAttachmentDownload(t *testing.T) {
	for _, tc := range []struct {
		name, method, rg, body, cache string
		private, session              bool
		status                        int
		offset, length                int64
	}{
		{"public GET", "GET", "", "GIF89a", "no-cache", false, false, 200, 0, 6},
		{"private session", "GET", "", "GIF89a", "private, no-cache", true, true, 200, 0, 6},
		{"HEAD", "HEAD", "", "", "no-cache", false, false, 200, 0, 6},
		{"range", "GET", "bytes=1-2", "IF", "no-cache", false, false, 206, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, repos, blobs := mocks.NewAttachmentStore(t), mocks.NewRepoMetaStore(t), mocks.NewBlobStore(t)
			a := domain.Attachment{ID: "id", RepoID: "original", Repo: repoName(t, "renamed"), Name: "café [1].gif", Size: 6, Digest: "sha256:test", ContentType: "image/gif"}
			vis := domain.VisibilityPublic
			if tc.private {
				vis = domain.VisibilityPrivate
			}
			store.EXPECT().GetAttachment(mock.Anything, a.ID).Return(a, nil).Once()
			repos.EXPECT().Get(mock.Anything, a.Repo).Return(domain.Repo{ID: a.RepoID, Name: a.Repo, Visibility: vis}, nil).Once()
			if tc.method != "HEAD" {
				blobs.EXPECT().Open(mock.Anything, a.BlobKey(), tc.offset, tc.length).Return(io.NopCloser(strings.NewReader(tc.body)), ports.BlobInfo{}, nil).Once()
			}
			cfg := Config{Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t), Attachments: usecase.NewAttachments(store, nil, repos, nil, 0, 0), AttachmentBlobs: blobs}
			req := httptest.NewRequest(tc.method, "/-/attachments/id/caf%C3%A9%20%5B1%5D.gif", nil)
			req.Header.Set("Range", tc.rg)
			if tc.session {
				cfg.Sessions = newVerifier(t, "valid", nil)
				cfg.Limiter = &countingLimiter{}
				req.AddCookie(&http.Cookie{Name: CookieName, Value: "valid"})
			}
			rec := httptest.NewRecorder()
			newTestServer(t, cfg).ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code)
			assert.Equal(t, tc.body, rec.Body.String())
			assertAttachmentHeaders(t, rec.Header(), tc.cache, tc.length)
		})
	}
}

func assertAttachmentHeaders(t *testing.T, h http.Header, cache string, length int64) {
	t.Helper()
	assert.Equal(t, "image/gif", h.Get("Content-Type"))
	assert.Equal(t, "nosniff", h.Get("X-Content-Type-Options"))
	assert.Equal(t, rawCSP, h.Get("Content-Security-Policy"))
	assert.Equal(t, cache, h.Get("Cache-Control"))
	assert.Equal(t, "inline; filename*=UTF-8''caf%C3%A9%20%5B1%5D.gif", h.Get("Content-Disposition"))
	assert.Equal(t, `"sha256:test"`, h.Get("ETag"))
	assert.Equal(t, strconv.FormatInt(length, 10), h.Get("Content-Length"))
}

func TestAttachmentDownloadNotFound(t *testing.T) {
	for _, tc := range []struct {
		name, id, filename string
		visibility         domain.Visibility
		repoID             domain.RepoID
		missingRepo        bool
	}{
		{"unknown", "unknown", "shot.gif", "", "", false},
		{"pending", "pending", "shot.gif", "", "", false},
		{"wrong name", "id", "other.gif", domain.VisibilityPublic, "original", false},
		{"private anonymous", "id", "shot.gif", domain.VisibilityPrivate, "original", false},
		{"replaced", "id", "shot.gif", domain.VisibilityPublic, "replacement", false},
		{"deleted", "id", "shot.gif", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, repos := mocks.NewAttachmentStore(t), mocks.NewRepoMetaStore(t)
			a := domain.Attachment{ID: tc.id, RepoID: "original", Repo: repoName(t, "demo"), Name: "shot.gif"}
			if tc.id != "id" {
				store.EXPECT().GetAttachment(mock.Anything, tc.id).Return(domain.Attachment{}, domain.ErrNotFound).Once()
			} else {
				store.EXPECT().GetAttachment(mock.Anything, tc.id).Return(a, nil).Once()
				var err error
				if tc.missingRepo {
					err = domain.ErrNotFound
				}
				repos.EXPECT().Get(mock.Anything, a.Repo).Return(domain.Repo{ID: tc.repoID, Name: a.Repo, Visibility: tc.visibility}, err).Once()
			}
			cfg := Config{Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t), Attachments: usecase.NewAttachments(store, nil, repos, nil, 0, 0), AttachmentBlobs: mocks.NewBlobStore(t)}
			rec := httptest.NewRecorder()
			newTestServer(t, cfg).ServeHTTP(rec, httptest.NewRequest("GET", "/-/attachments/"+tc.id+"/"+tc.filename, nil))
			assert.Equal(t, http.StatusNotFound, rec.Code)
			assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		})
	}
}

func multipartUpload(t *testing.T, target, field, filename string, data []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if field != "" {
		part, err := mw.CreateFormFile(field, filename)
		require.NoError(t, err)
		_, err = part.Write(data)
		require.NoError(t, err)
	}
	require.NoError(t, mw.Close())
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "https://forge.example")
	return req
}

func TestAttachmentUpload(t *testing.T) {
	uploader := mocks.NewAttachmentUploader(t)
	want := domain.Attachment{
		ID: "0123456789abcdef0123456789abcdef", RepoID: "fedcba9876543210fedcba9876543210",
		Repo: repoName(t, "demo"), Name: "shot [1].gif", Size: 6, ContentType: "image/gif",
	}
	uploader.EXPECT().Upload(mock.Anything, mock.MatchedBy(func(p domain.Principal) bool { return !p.IsAnonymous() }), repoName(t, "demo"), "shot [1].gif", int64(6), mock.Anything).
		RunAndReturn(func(_ context.Context, _ domain.Principal, _ domain.RepoName, _ string, _ int64, r io.Reader) (domain.Attachment, error) {
			b, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Equal(t, "GIF89a", string(b))
			return want, nil
		}).Once()

	cfg := Config{
		Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t),
		AttachmentUploader: uploader,
		Sessions:           newVerifier(t, "valid", nil),
		Limiter:            &countingLimiter{},
		PublicURL:          "https://forge.example",
	}
	req := multipartUpload(t, "/demo/-/attachments", "file", "shot [1].gif", []byte("GIF89a"))
	req.AddCookie(&http.Cookie{Name: CookieName, Value: "valid"})
	rec := httptest.NewRecorder()
	newTestServer(t, cfg).ServeHTTP(rec, req)

	require.Equal(t, http.StatusCreated, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	var got struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		URL      string `json:"url"`
		Markdown string `json:"markdown"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, want.ID, got.ID)
	assert.Equal(t, want.Name, got.Name)
	assert.Equal(t, "/-/attachments/0123456789abcdef0123456789abcdef/shot%20%5B1%5D.gif", got.URL)
	assert.Equal(t, `![shot \[1\]\.gif](/-/attachments/0123456789abcdef0123456789abcdef/shot%20%5B1%5D.gif)`, got.Markdown)
}

func TestAttachmentUploadErrors(t *testing.T) {
	t.Run("anonymous is refused by gate", func(t *testing.T) {
		cfg := Config{
			Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t),
			AttachmentUploader: mocks.NewAttachmentUploader(t),
			Sessions:           newVerifier(t, "valid", nil),
			Limiter:            &countingLimiter{},
			PublicURL:          "https://forge.example",
		}
		req := multipartUpload(t, "/demo/-/attachments", "file", "shot.gif", []byte("GIF89a"))
		rec := httptest.NewRecorder()
		newTestServer(t, cfg).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusForbidden, rec.Code)
	})

	for _, tc := range []struct {
		name   string
		err    error
		status int
	}{
		{"invalid", domain.ErrInvalid, http.StatusBadRequest},
		{"too large or quota", domain.ErrResourceExhausted, http.StatusRequestEntityTooLarge},
		{"not found", domain.ErrNotFound, http.StatusNotFound},
		{"forbidden", domain.ErrForbidden, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uploader := mocks.NewAttachmentUploader(t)
			uploader.EXPECT().Upload(mock.Anything, mock.Anything, repoName(t, "demo"), "shot.gif", int64(6), mock.Anything).
				Return(domain.Attachment{}, tc.err).Once()
			cfg := Config{
				Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t),
				AttachmentUploader: uploader,
				Sessions:           newVerifier(t, "valid", nil),
				Limiter:            &countingLimiter{},
				PublicURL:          "https://forge.example",
			}
			req := multipartUpload(t, "/demo/-/attachments", "file", "shot.gif", []byte("GIF89a"))
			req.AddCookie(&http.Cookie{Name: CookieName, Value: "valid"})
			rec := httptest.NewRecorder()
			newTestServer(t, cfg).ServeHTTP(rec, req)
			assert.Equal(t, tc.status, rec.Code)
			assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
			assert.Contains(t, rec.Body.String(), `"error"`)
		})
	}

	t.Run("missing file field", func(t *testing.T) {
		cfg := Config{
			Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t),
			AttachmentUploader: mocks.NewAttachmentUploader(t),
			Sessions:           newVerifier(t, "valid", nil),
			Limiter:            &countingLimiter{},
			PublicURL:          "https://forge.example",
		}
		req := multipartUpload(t, "/demo/-/attachments", "", "", nil)
		req.AddCookie(&http.Cookie{Name: CookieName, Value: "valid"})
		rec := httptest.NewRecorder()
		newTestServer(t, cfg).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), `"error"`)
	})

	t.Run("body exceeds max bytes", func(t *testing.T) {
		cfg := Config{
			Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t),
			AttachmentUploader: mocks.NewAttachmentUploader(t),
			AttachmentMax:      16,
			Sessions:           newVerifier(t, "valid", nil),
			Limiter:            &countingLimiter{},
			PublicURL:          "https://forge.example",
		}
		req := multipartUpload(t, "/demo/-/attachments", "file", "big.gif", bytes.Repeat([]byte("a"), attachmentMultipartOverhead+64))
		req.AddCookie(&http.Cookie{Name: CookieName, Value: "valid"})
		rec := httptest.NewRecorder()
		newTestServer(t, cfg).ServeHTTP(rec, req)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
		assert.Contains(t, rec.Body.String(), `"error"`)
	})

	t.Run("attach URL only on signed-in composers", func(t *testing.T) {
		withAttach := renderToString(t, IssueNew(Layout{}, IssueNewPage{Action: "/demo/issues", Cancel: "/demo/issues", AttachURL: "/demo/-/attachments"}))
		assert.Contains(t, withAttach, `data-attach-url="/demo/-/attachments"`)
		anonForm := renderToString(t, IssueForm(Layout{}, IssueFormPage{Action: "/demo/issues/submit", Cancel: "/demo/issues"}))
		assert.NotContains(t, anonForm, "data-attach-url")
	})
}
