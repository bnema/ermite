// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// clients are the generated Connect clients of one caller.
type clients struct {
	repo   ermiteconnect.RepoServiceClient
	git    ermiteconnect.GitServiceClient
	token  ermiteconnect.TokenServiceClient
	event  ermiteconnect.EventServiceClient
	server ermiteconnect.ServerServiceClient
	mr     ermiteconnect.MergeRequestServiceClient
	issue  ermiteconnect.IssueServiceClient

	session ermiteconnect.SessionServiceClient
	runner  ermiteconnect.RunnerServiceClient
	run     ermiteconnect.RunServiceClient

	secret ermiteconnect.SecretServiceClient
	vars   ermiteconnect.VariableServiceClient
	env    ermiteconnect.EnvironmentServiceClient
}

// bearerTransport adds the Authorization header of a secret, if any.
type bearerTransport struct {
	secret string
	// freshClient, when set, gives every request its own client address
	// through X-Forwarded-For (the harness trusts the loopback proxy), so that
	// many failed calls do not block the one client of the test.
	freshClient *atomic.Uint32
	next        http.RoundTripper
}

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.secret != "" {
		r.Header.Set("Authorization", "Bearer "+b.secret)
	}
	if b.freshClient != nil {
		n := b.freshClient.Add(1)
		r.Header.Set("X-Forwarded-For", fmt.Sprintf("198.51.100.%d", n%250+1))
	}
	return b.next.RoundTrip(r)
}

// newClients builds the clients of the API at base for a secret ("" is
// anonymous), speaking the Connect protocol with the given options.
func newClients(base, secret string, opts ...connecthttp.Option) *clients {
	hc := &http.Client{Transport: bearerTransport{secret: secret, next: http.DefaultTransport}}
	return newClientsOn(hc, base, opts...)
}

// newDisposableClients is newClients for a caller whose failures must not
// count against the others: every call comes from a new client address.
func newDisposableClients(base, secret string) *clients {
	hc := &http.Client{Transport: bearerTransport{secret: secret, freshClient: new(atomic.Uint32), next: http.DefaultTransport}}
	return newClientsOn(hc, base)
}

func newClientsOn(hc connecthttp.HTTPClient, base string, opts ...connecthttp.Option) *clients {
	return &clients{
		repo:   ermiteconnect.NewRepoServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		git:    ermiteconnect.NewGitServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		token:  ermiteconnect.NewTokenServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		event:  ermiteconnect.NewEventServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		server: ermiteconnect.NewServerServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		mr:     ermiteconnect.NewMergeRequestServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		issue:  ermiteconnect.NewIssueServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),

		session: ermiteconnect.NewSessionServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		runner:  ermiteconnect.NewRunnerServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		run:     ermiteconnect.NewRunServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),

		secret: ermiteconnect.NewSecretServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		vars:   ermiteconnect.NewVariableServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
		env:    ermiteconnect.NewEnvironmentServiceClient(connect.NewClient(connecthttp.NewTransport(hc, base, append([]connecthttp.Option{connecthttp.WithReadMaxBytes(0)}, opts...)...))),
	}
}

// api returns the clients of a caller of the harness' server.
func (h *harness) api(secret string, opts ...connecthttp.Option) *clients {
	return newClients(h.url("/-/api"), secret, opts...)
}

// codeName names the Connect code of err, "ok" for nil.
func codeName(err error) string {
	if err == nil {
		return "ok"
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce.Code().String()
	}
	return "non-connect: " + err.Error()
}

// seed creates a repository through the use case as root and pushes one
// commit per file to its main branch with git. The event log holds the events
// of both when it returns, so a watch started next does not receive them.
func (h *harness) seed(name string, vis domain.Visibility, files ...string) {
	h.t.Helper()
	logged := h.watchLog()
	defer logged.stop()
	_, err := h.forge.Repos.Create(h.ctx, domain.Root(), ports.CreateRepoParams{Name: h.name(name), Visibility: vis})
	require.NoError(h.t, err)
	logged.await(domain.RepoCreated{}.EventKind())
	if len(files) == 0 {
		return
	}
	wt := h.workTree("main", files...)
	h.mustGit(wt, "push", "-q", h.urlAuth(adminToken, "/"+name+".git"), "main")
	logged.await(domain.PushEvent{}.EventKind())
}

// logWatch follows the event log from inside the server: publishing an event
// returns before the log holds it.
type logWatch struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc
	kinds  chan string // closed when the watch ends
	err    error       // how it ended, once kinds is closed
}

func (h *harness) watchLog() *logWatch {
	h.t.Helper()
	ctx, cancel := waitContext(h.ctx, h.t)
	w := &logWatch{t: h.t, ctx: ctx, cancel: cancel, kinds: make(chan string)}
	ready := make(chan struct{})
	go func() {
		defer close(w.kinds)
		w.err = h.forge.EventLog.Watch(ctx, domain.Root(), ports.WatchParams{Ready: func() { close(ready) }}, func(we ports.WatchEvent) error {
			if we.Event == nil {
				return nil
			}
			select {
			case w.kinds <- we.Event.EventKind():
			case <-ctx.Done():
			}
			return nil
		})
	}()
	select {
	case <-ready:
	case _, ok := <-w.kinds: // an event comes after ready: only the end matters
		if !ok {
			cancel()
			h.t.Fatalf("the watch of the event log did not start: %v", w.err)
		}
	}
	return w
}

// await waits for the next event of a kind.
func (w *logWatch) await(kind string) {
	w.t.Helper()
	for got := range w.kinds {
		if got == kind {
			return
		}
	}
	w.t.Fatalf("no %s in the event log: %v", kind, errors.Join(w.err, w.ctx.Err()))
}

// stop ends the watch and waits until it is no longer counted.
func (w *logWatch) stop() {
	w.cancel()
	for range w.kinds {
		continue // until the watch returned
	}
}

// writeFile commits a file with the given bytes to a work tree.
func (h *harness) writeFile(wt, path string, data []byte) {
	h.t.Helper()
	full := filepath.Join(wt, path)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(h.t, os.WriteFile(full, data, 0o644))
	h.mustGit(wt, "add", path)
	h.mustGit(wt, "commit", "-q", "-m", "add "+path)
}

// stream is a running Watch: its events, and how it ended.
type stream struct {
	events chan *pb.Event
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

// watch starts a Watch and collects its events. The stream is cancelled when
// the test ends.
func (h *harness) watch(c *clients, resume string, topics ...string) *stream {
	h.t.Helper()
	ctx, cancel := context.WithCancel(h.ctx)
	h.t.Cleanup(cancel)
	st, err := c.event.Watch(ctx, &pb.WatchRequest{Topics: topics, ResumeAfter: resume})
	require.NoError(h.t, err)
	s := &stream{events: make(chan *pb.Event, 256), done: make(chan struct{}), cancel: cancel}
	go func() {
		defer close(s.done)
		defer close(s.events)
		var streamErr error
		for {
			msg, err := st.Receive()
			if err != nil {
				streamErr = err
				break
			}
			s.events <- msg.GetEvent()
		}
		if errors.Is(streamErr, io.EOF) {
			streamErr = nil
		}
		s.err = streamErr
		_ = st.Close()
	}()
	return s
}

// next returns the next event or fails after d. Mergeability events, which
// arrive asynchronously after a push or an opening, are skipped: use
// nextAny to see them.
func (s *stream) next(t *testing.T, d time.Duration) *pb.Event {
	t.Helper()
	for {
		ev := s.nextAny(t, d)
		if ev.GetMergeRequestMergeability() == nil {
			return ev
		}
	}
}

// nextAny returns the next event, whatever its kind, or fails after d.
func (s *stream) nextAny(t *testing.T, d time.Duration) *pb.Event {
	t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			t.Fatalf("the stream ended: %v", s.err)
		}
		return ev
	case <-time.After(d):
		t.Fatalf("no event within %v", d)
	}
	return nil
}

// readBlob reads a whole GetBlob stream and returns its messages.
func readBlob(ctx context.Context, c *clients, req *pb.GetBlobRequest) ([]*pb.GetBlobResponse, error) {
	st, err := c.git.GetBlob(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var msgs []*pb.GetBlobResponse
	var streamErr error
	for {
		msg, err := st.Receive()
		if err != nil {
			streamErr = err
			break
		}
		msgs = append(msgs, msg)
	}
	if errors.Is(streamErr, io.EOF) {
		streamErr = nil
	}
	if err := streamErr; err != nil && !errors.Is(err, io.EOF) {
		return msgs, err
	}
	return msgs, nil
}
