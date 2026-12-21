// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strconv"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httprange"
	"bnema.dev/zerowrap"
)

func (s *Server) attachmentDownload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), rawTimeout)
	defer cancel()
	a, visibility, err := s.cfg.Attachments.GetWithVisibility(ctx, principal(ctx), r.PathValue("id"))
	if err != nil || a.Name != r.PathValue("name") {
		attachmentNotFound(w, r)
		return
	}
	etag := strconv.Quote(a.Digest)
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		attachmentHeaders(w.Header(), a, visibility, etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	offset, length, partial, err := httprange.Select(r, a.Size, etag)
	if err != nil {
		attachmentHeaders(w.Header(), a, visibility, etag)
		w.Header().Set("Content-Range", httprange.Unsatisfied(a.Size))
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	if r.Method == http.MethodHead {
		attachmentHeaders(w.Header(), a, visibility, etag)
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	body, _, err := s.cfg.AttachmentBlobs.Open(ctx, a.BlobKey(), offset, length)
	if err != nil {
		attachmentNotFound(w, r)
		return
	}
	defer func() { _ = body.Close() }()
	attachmentHeaders(w.Header(), a, visibility, etag)
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	if partial {
		w.Header().Set("Content-Range", httprange.ContentRange(offset, length, a.Size))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if _, err := io.CopyN(w, body, length); err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("attachment", a.ID).Msg("attachment stream failed")
		panic(http.ErrAbortHandler)
	}
}

func attachmentNotFound(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", noStore)
	http.NotFound(w, r)
}

func attachmentHeaders(h http.Header, a domain.Attachment, visibility domain.Visibility, etag string) {
	h.Set("Content-Type", a.ContentType)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", rawCSP)
	h.Set("Content-Disposition", "inline; filename*=UTF-8''"+rfc5987(a.Name))
	h.Set("ETag", etag)
	h.Set("Accept-Ranges", "bytes")
	varyCookie(h)
	if h.Get("Cache-Control") == noStore {
		return
	}
	if visibility == domain.VisibilityPrivate {
		h.Set("Cache-Control", "private, no-cache")
	} else {
		h.Set("Cache-Control", "no-cache")
	}
}

const attachmentMultipartOverhead = 1 << 20

func (s *Server) attachmentUploadURL(ctx context.Context, repo string) string {
	if s.cfg.AttachmentUploader == nil || principal(ctx).IsAnonymous() {
		return ""
	}
	return "/" + repo + "/-/attachments"
}

func (s *Server) attachmentUpload(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), rawTimeout)
	defer cancel()
	repo, err := domain.ParseRepoName(r.PathValue("repo"))
	if err != nil {
		writeAttachmentJSONError(w, http.StatusNotFound, "repository not found")
		return
	}
	limit := s.cfg.AttachmentMax
	if limit <= 0 {
		limit = domain.DefaultAttachmentMax
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit+attachmentMultipartOverhead)
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeAttachmentJSONError(w, http.StatusRequestEntityTooLarge, "image is too large")
			return
		}
		writeAttachmentJSONError(w, http.StatusBadRequest, "expected a multipart image upload")
		return
	}
	defer func() {
		if r.MultipartForm != nil {
			_ = r.MultipartForm.RemoveAll()
		}
	}()
	file, hdr, err := r.FormFile("file")
	if err != nil {
		writeAttachmentJSONError(w, http.StatusBadRequest, "missing image file")
		return
	}
	defer func() { _ = file.Close() }()
	name := filepath.Base(hdr.Filename)
	a, err := s.cfg.AttachmentUploader.Upload(ctx, principal(ctx), repo, name, hdr.Size, file)
	if err != nil {
		status, msg := attachmentUploadError(err)
		writeAttachmentJSONError(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", noStore)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		URL      string `json:"url"`
		Markdown string `json:"markdown"`
	}{
		ID:       a.ID,
		Name:     a.Name,
		URL:      a.Path(),
		Markdown: a.MarkdownLink(""),
	})
}

func attachmentUploadError(err error) (int, string) {
	switch {
	case errors.Is(err, domain.ErrUnauthenticated):
		return http.StatusUnauthorized, "sign in to attach images"
	case errors.Is(err, domain.ErrForbidden):
		return http.StatusForbidden, "permission denied"
	case errors.Is(err, domain.ErrNotFound):
		return http.StatusNotFound, "repository not found"
	case errors.Is(err, domain.ErrResourceExhausted):
		return http.StatusRequestEntityTooLarge, "image exceeds size or repository quota"
	case domain.IsInvalid(err):
		return http.StatusBadRequest, "invalid image or filename (PNG, JPEG, GIF or WebP, up to 100 characters)"
	default:
		return http.StatusInternalServerError, "could not store image"
	}
}

func writeAttachmentJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", noStore)
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Error string `json:"error"`
	}{Error: msg})
}
