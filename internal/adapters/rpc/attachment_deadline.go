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
	// releaseUploadTimeout bounds a release asset upload (assets can be much
	// larger than attachments, while idle stalls still time out at 30 s).
	releaseUploadTimeout = 30 * time.Minute
	// unaryBodyTimeout bounds reading the request body of non-streaming RPCs.
	unaryBodyTimeout = 30 * time.Second
)

// attachmentDeadline moves the read deadline of one upload request.
type attachmentDeadline struct {
	rc   *http.ResponseController
	idle time.Duration
	end  time.Time
	// bodyDone is set once the body has returned io.EOF. From then on the
	// HTTP/1.1 server owns the read deadline: it clears it to watch the
	// connection for the next request, and a deadline set back would cancel
	// the connection while the handler still works.
	bodyDone atomic.Bool
}

type attachmentDeadlineKey struct{}

// extend gives the client idle more time to send its next message, never past
// the end of the upload.
func (d *attachmentDeadline) extend() error {
	if d == nil || d.bodyDone.Load() {
		return nil
	}
	next := time.Now().Add(d.idle)
	if next.After(d.end) {
		next = d.end
	}
	return d.rc.SetReadDeadline(next)
}

func attachmentDeadlineFrom(ctx context.Context) *attachmentDeadline {
	d, _ := ctx.Value(attachmentDeadlineKey{}).(*attachmentDeadline)
	return d
}

// withUploadDeadline arms the read deadlines of a streaming upload request;
// the handler extends them after each message it receives.
func withUploadDeadline(next http.Handler, idle, total time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		d := &attachmentDeadline{rc: http.NewResponseController(w), idle: idle, end: time.Now().Add(total)}
		if err := d.extend(); err != nil && !errors.Is(err, http.ErrNotSupported) {
			log := zerowrap.FromCtx(r.Context())
			log.Error().Err(err).Msg("set upload read deadline")
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), attachmentDeadlineKey{}, d))
		r.Body = &attachmentBody{ReadCloser: r.Body, deadline: d}
		next.ServeHTTP(w, r)
	})
}

// withUnaryBodyDeadline bounds reading the request body of a unary or
// server-streaming RPC, lifting the deadline once the request body reaches
// io.EOF so long-lived responses are not affected. On a non-EOF error (such as
// a read timeout), the deadline stays in place so net/http's post-handler body
// drain cannot block on a stalled client.
func withUnaryBodyDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(unaryBodyTimeout)); err == nil {
			r.Body = &unaryDeadlineBody{ReadCloser: r.Body, rc: rc}
		}
		next.ServeHTTP(w, r)
	})
}

type unaryDeadlineBody struct {
	io.ReadCloser
	rc      *http.ResponseController
	cleared atomic.Bool
}

func (b *unaryDeadlineBody) clear() {
	if b.cleared.CompareAndSwap(false, true) {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
}

func (b *unaryDeadlineBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if errors.Is(err, io.EOF) {
		b.clear()
	}
	return n, err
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

// deadlineMux wraps every RPC mounted through it with either a streaming
// upload deadline (for known client-streaming upload procedures) or a bounded
// unary request-body read deadline.
type deadlineMux struct {
	mux     *http.ServeMux
	uploads map[string]time.Duration
}

func (m deadlineMux) Handle(pattern string, h http.Handler) {
	if total, ok := m.uploads[pattern]; ok {
		m.mux.Handle(pattern, withUploadDeadline(h, attachmentIdleTimeout, total))
		return
	}
	m.mux.Handle(pattern, withUnaryBodyDeadline(h))
}
