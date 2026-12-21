// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type webPipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newWebPipeListener() *webPipeListener {
	return &webPipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *webPipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *webPipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *webPipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *webPipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	server, client := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestShortBodyReadDeadlineTimesOutStalledJSONBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ln := newWebPipeListener()
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, ok := jsonBody(w, r)
			if ok {
				w.WriteHeader(http.StatusOK)
			}
		})}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			transport.CloseIdleConnections()
		}()

		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://ermite.test"+loginFinishPath, pr)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = 64

		start := time.Now()
		go func() {
			_, _ = pw.Write([]byte(`{"ceremony":"`))
			// Stall without finishing the body.
		}()
		resp, err := (&http.Client{Transport: transport}).Do(req)
		elapsed := time.Since(start)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusRequestTimeout, resp.StatusCode)
		assert.Equal(t, shortBodyReadTimeout, elapsed)
	})
}
