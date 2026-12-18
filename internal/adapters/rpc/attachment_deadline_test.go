// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// pipeListener serves HTTP over in-memory pipes, so that a synctest bubble
// owns the connections and their deadlines.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.TCPAddr{} }

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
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

// stalledUpload serves the attachment API in the bubble, sends the messages
// with send, and returns when the reservation was refunded and the error of
// the upload.
func stalledUpload(t *testing.T, h2 bool, size int64, send func(ermiteconnect.AttachmentServiceUploadAttachmentClientStream, <-chan struct{})) (time.Duration, error) {
	t.Helper()
	auth := mocks.NewAuthService(t)
	auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
	repos, store, clock, blobs := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t), mocks.NewBlobStore(t)
	repo := domain.Repo{ID: "id-demo", Name: mustRepoName(t, "demo"), Visibility: domain.VisibilityPublic}
	repos.EXPECT().Get(mock.Anything, repo.Name).Return(repo, nil).Once()
	clock.EXPECT().Now().Return(time.Now()).Once()
	store.EXPECT().ReserveAttachment(mock.Anything, mock.Anything, domain.DefaultAttachmentQuota).Return(nil).Once()
	blobs.EXPECT().Put(mock.Anything, mock.Anything, mock.Anything, size).RunAndReturn(func(_ context.Context, _ string, r io.Reader, _ int64) (ports.BlobInfo, error) {
		_, err := io.Copy(io.Discard, r)
		return ports.BlobInfo{}, err
	}).Maybe()
	blobs.EXPECT().Delete(mock.Anything, mock.Anything).Return(nil).Once()
	refunded := make(chan time.Duration, 1)
	start := time.Now()
	store.EXPECT().RefundAttachment(mock.Anything, repo.ID, mock.Anything).Run(func(context.Context, domain.RepoID, string) {
		refunded <- time.Since(start)
	}).Return(nil).Once()

	ln := newPipeListener()
	var protocols http.Protocols
	protocols.SetHTTP1(!h2)
	protocols.SetUnencryptedHTTP2(h2)
	srv := &http.Server{Handler: New(Config{Auth: auth, Attachments: usecase.NewAttachments(store, blobs, repos, clock, 0, 0)}).Handler(), Protocols: &protocols}
	go func() { _ = srv.Serve(ln) }()
	transport := &http.Transport{DialContext: ln.dial, Protocols: &protocols}
	defer func() {
		// Shutdown waits for the server connections, so none outlives the bubble.
		transport.CloseIdleConnections()
		assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
		transport.CloseIdleConnections()
	}()
	client := ermiteconnect.NewAttachmentServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: transport}, "http://ermite.test")))
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set("Authorization", "Bearer key")
	stream, err := client.UploadAttachment(ctx)
	require.NoError(t, err)
	stop := make(chan struct{})
	defer close(stop)
	go send(stream, stop)
	elapsed := <-refunded // Blocks durably, so fake time runs to the deadline.
	_, err = stream.CloseAndReceive()
	return elapsed, err
}

// forHTTPVersions runs test in a bubble over HTTP/1.1 and over HTTP/2, whose
// read deadlines work differently.
func forHTTPVersions(t *testing.T, test func(t *testing.T, h2 bool)) {
	t.Helper()
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP/1.1", true: "HTTP/2"}[h2], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { test(t, h2) })
		})
	}
}

// A client that stops sending is cut off after the idle timeout, and its
// reservation is refunded.
func TestAttachmentRPCIdleTimeout(t *testing.T) {
	forHTTPVersions(t, func(t *testing.T, h2 bool) {
		elapsed, err := stalledUpload(t, h2, 6, func(stream ermiteconnect.AttachmentServiceUploadAttachmentClientStream, _ <-chan struct{}) {
			_ = stream.Send(attachmentMetadata("shot.gif", 6))
		})
		requireCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, attachmentIdleTimeout, elapsed)
	})
}

// A client that trickles data, each message within the idle timeout, is cut
// off at the upload timeout, and its reservation is refunded.
func TestAttachmentRPCUploadTimeout(t *testing.T) {
	forHTTPVersions(t, func(t *testing.T, h2 bool) {
		size := domain.DefaultAttachmentMax
		elapsed, err := stalledUpload(t, h2, size, func(stream ermiteconnect.AttachmentServiceUploadAttachmentClientStream, stop <-chan struct{}) {
			head := make([]byte, 512)
			copy(head, "GIF89a")
			if stream.Send(attachmentMetadata("shot.gif", size)) != nil || stream.Send(attachmentData(head)) != nil {
				return
			}
			tick := time.NewTicker(attachmentIdleTimeout - time.Second)
			defer tick.Stop()
			for {
				select {
				case <-stop:
					return
				case <-tick.C:
					if stream.Send(attachmentData([]byte{0})) != nil {
						return
					}
				}
			}
		})
		requireCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, attachmentUploadTimeout, elapsed)
	})
}

// connectEnvelopes frames messages as a Connect streaming request body.
func connectEnvelopes(t *testing.T, messages ...proto.Message) []byte {
	t.Helper()
	var body []byte
	for _, m := range messages {
		data, err := proto.Marshal(m)
		require.NoError(t, err)
		body = append(body, 0)
		body = binary.BigEndian.AppendUint32(body, uint32(len(data)))
		body = append(body, data...)
	}
	return body
}

// readUploadResponse decodes a Connect streaming response: one message, then
// an end-of-stream message without an error.
func readUploadResponse(t *testing.T, body io.Reader) *pb.UploadAttachmentResponse {
	t.Helper()
	var res *pb.UploadAttachmentResponse
	for {
		var prefix [5]byte
		_, err := io.ReadFull(body, prefix[:])
		require.NoError(t, err)
		data := make([]byte, binary.BigEndian.Uint32(prefix[1:]))
		_, err = io.ReadFull(body, data)
		require.NoError(t, err)
		if prefix[0]&0b10 != 0 { // end of stream
			assert.JSONEq(t, "{}", string(data))
			return res
		}
		res = &pb.UploadAttachmentResponse{}
		require.NoError(t, proto.Unmarshal(data, res))
	}
}

// A handler that keeps working after a Content-Length body ends must not have
// its HTTP/1.1 connection cut by an upload read deadline: the server watches
// that connection for the next request once the body is read.
func TestAttachmentRPCDeadlineAfterBodyKeepsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth, up := mocks.NewAuthService(t), mocks.NewAttachmentUploader(t)
		auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Times(2)
		a := domain.Attachment{ID: "abcdef", Repo: mustRepoName(t, "demo"), Name: "shot.gif", Size: 6, ContentType: "image/gif"}
		up.EXPECT().Upload(mock.Anything, domain.Root(), a.Repo, a.Name, a.Size, mock.Anything).RunAndReturn(func(ctx context.Context, _ domain.Principal, _ domain.RepoName, _ string, _ int64, body io.Reader) (domain.Attachment, error) {
			if _, err := io.Copy(io.Discard, body); err != nil {
				return domain.Attachment{}, err
			}
			select { // Work past the idle timeout after the body ended.
			case <-time.After(attachmentIdleTimeout + time.Second):
				return a, nil
			case <-ctx.Done():
				return domain.Attachment{}, ctx.Err()
			}
		}).Times(2)

		ln := newPipeListener()
		var protocols http.Protocols
		protocols.SetHTTP1(true)
		srv := &http.Server{Handler: New(Config{Auth: auth, Attachments: up}).Handler(), Protocols: &protocols}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial, Protocols: &protocols}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
		}()
		body := connectEnvelopes(t, attachmentMetadata(a.Name, a.Size), attachmentData([]byte("GIF89a")))
		for i := range 2 {
			var reused bool
			ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused }})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://ermite.test"+ermiteconnect.AttachmentServiceUploadAttachmentProcedure, bytes.NewReader(body))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/connect+proto")
			req.Header.Set("Authorization", "Bearer key")
			res, err := transport.RoundTrip(req)
			require.NoError(t, err)
			assert.Equal(t, int64(len(body)), req.ContentLength)
			require.Equal(t, http.StatusOK, res.StatusCode)
			got := readUploadResponse(t, res.Body)
			require.NoError(t, res.Body.Close())
			require.NotNil(t, got, "request %d", i)
			assert.Equal(t, a.ID, got.GetAttachment().GetId())
			assert.Equal(t, i == 1, reused, "request %d", i)
			synctest.Wait() // The transport returns the connection to its idle pool.
		}
	})
}
