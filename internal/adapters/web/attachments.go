// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"io"
	"net/http"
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
