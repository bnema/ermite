// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"bnema.dev/zerowrap"
)

// An upload holds a quota reservation until it ends, so a stalled or slow
// client must not keep its stream open forever. The HTTP server has no body
// read timeout (Git pushes can be long), and Receive does not watch the
// context, so the attachment mount sets read deadlines on the connection,
// which interrupt a blocked Receive; the upload then aborts and refunds.
const (
	// attachmentIdleTimeout is the longest wait for the next message.
	attachmentIdleTimeout = 30 * time.Second
	// attachmentUploadTimeout bounds the whole upload: at the 10 MiB default
	// file limit, the client must send at about 18 KiB/s or faster.
	attachmentUploadTimeout = 10 * time.Minute
)

// attachmentDeadline moves the read deadline of one upload request.
type attachmentDeadline struct {
	rc  *http.ResponseController
	end time.Time
	// bodyDone is set once the body has returned io.EOF. From then on the
	// HTTP/1.1 server owns the read deadline: it clears it to watch the
	// connection for the next request, and a deadline set back would cancel
	// the connection while the handler still works.
	bodyDone atomic.Bool
}

type attachmentDeadlineKey struct{}

// extend gives the client attachmentIdleTimeout more to send its next
// message, never past the end of the upload.
func (d *attachmentDeadline) extend() error {
	if d == nil || d.bodyDone.Load() {
		return nil
	}
	next := time.Now().Add(attachmentIdleTimeout)
	if next.After(d.end) {
		next = d.end
	}
	return d.rc.SetReadDeadline(next)
}

func attachmentDeadlineFrom(ctx context.Context) *attachmentDeadline {
	d, _ := ctx.Value(attachmentDeadlineKey{}).(*attachmentDeadline)
	return d
}

// withAttachmentDeadline arms the read deadlines of an upload request; the
// handler extends them after each message it receives.
func withAttachmentDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := &attachmentDeadline{rc: http.NewResponseController(w), end: time.Now().Add(attachmentUploadTimeout)}
		if err := d.extend(); err != nil {
			log := zerowrap.FromCtx(r.Context())
			log.Error().Err(err).Msg("set attachment upload read deadline")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), attachmentDeadlineKey{}, d))
		r.Body = &attachmentBody{ReadCloser: r.Body, deadline: d}
		next.ServeHTTP(w, r)
	})
}

// attachmentBody marks the deadline once the request body has ended.
type attachmentBody struct {
	io.ReadCloser
	deadline *attachmentDeadline
}

func (b *attachmentBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.deadline.bodyDone.Store(true)
	}
	return n, err
}

// attachmentMux wraps every handler mounted through it with the deadlines.
type attachmentMux struct{ mux *http.ServeMux }

func (m attachmentMux) Handle(pattern string, h http.Handler) {
	m.mux.Handle(pattern, withAttachmentDeadline(h))
}
