// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"net/http"
	"testing"
	"time"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// The read deadline of a request body never cuts a response that outlives it:
// an idle event stream or a long poll.
func TestLongResponseOutlivesBodyDeadline(t *testing.T) {
	const quiet = 4 * unaryBodyTimeout
	wait := func(ctx context.Context) error {
		select {
		case <-time.After(quiet):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	forHTTPVersions(t, func(t *testing.T, h2 bool) {
		auth := mocks.NewAuthService(t)
		auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil)
		events := mocks.NewEventService(t)
		events.EXPECT().Watch(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, _ domain.Principal, p ports.WatchParams, send func(ports.WatchEvent) error) error {
				p.Ready()
				if err := wait(ctx); err != nil {
					return err
				}
				return send(ports.WatchEvent{ID: "e1", Event: domain.ReleaseDeleted{}})
			}).Once()
		repos := mocks.NewRepoService(t)
		repos.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).
			RunAndReturn(func(ctx context.Context, _ domain.Principal, _ domain.RepoName) (domain.Repo, error) {
				if err := wait(ctx); err != nil {
					return domain.Repo{}, err
				}
				return domain.Repo{ID: "id-demo", Name: mustRepoName(t, "demo"), Visibility: domain.VisibilityPublic}, nil
			}).Once()
		repos.EXPECT().View(mock.Anything, mock.Anything).Return(ports.RepoView{}, nil).Once()

		ln := newPipeListener()
		var protocols http.Protocols
		protocols.SetHTTP1(!h2)
		protocols.SetUnencryptedHTTP2(h2)
		srv := &http.Server{Handler: New(Config{Auth: auth, Events: events, Repos: repos}).Handler(), Protocols: &protocols}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial, Protocols: &protocols}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			transport.CloseIdleConnections()
		}()
		conn := connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: transport}, "http://ermite.test"))
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer key")

		stream, err := ermiteconnect.NewEventServiceClient(conn).Watch(ctx, &pb.WatchRequest{})
		require.NoError(t, err)
		got, err := stream.Receive()
		require.NoError(t, err)
		assert.Equal(t, "e1", got.GetEvent().GetId())
		_, _ = stream.Receive()

		ctx, info = connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer key")
		_, err = ermiteconnect.NewRepoServiceClient(conn).GetRepo(ctx, &pb.GetRepoRequest{Repo: "demo"})
		require.NoError(t, err)
	})
}
