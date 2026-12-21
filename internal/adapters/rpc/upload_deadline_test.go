// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"io"
	"net/http"
	"testing"
	"testing/synctest"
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

func TestReleaseAssetUploadIdleTimeout(t *testing.T) {
	forHTTPVersions(t, func(t *testing.T, h2 bool) {
		auth := mocks.NewAuthService(t)
		auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
		rel := mocks.NewReleaseService(t)
		aborted := make(chan time.Duration, 1)
		start := time.Now()
		rel.EXPECT().UploadAsset(mock.Anything, mock.Anything, mustRepoName(t, "demo"), mock.Anything, mock.Anything).
			RunAndReturn(func(_ context.Context, _ domain.Principal, _ domain.RepoName, _ ports.UploadAssetParams, r io.Reader) (domain.ReleaseAsset, error) {
				_, err := io.Copy(io.Discard, r)
				aborted <- time.Since(start)
				return domain.ReleaseAsset{}, err
			}).Once()

		ln := newPipeListener()
		var protocols http.Protocols
		protocols.SetHTTP1(!h2)
		protocols.SetUnencryptedHTTP2(h2)
		srv := &http.Server{Handler: New(Config{Auth: auth, Releases: rel}).Handler(), Protocols: &protocols}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial, Protocols: &protocols}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			transport.CloseIdleConnections()
		}()

		client := ermiteconnect.NewReleaseServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: transport}, "http://ermite.test")))
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer key")
		stream, err := client.UploadReleaseAsset(ctx)
		require.NoError(t, err)
		go func() {
			_ = stream.Send(&pb.UploadReleaseAssetRequest{
				Repo:      "demo",
				ReleaseId: 1,
				Name:      "app.tar.gz",
				Size:      1024,
				Data:      []byte("head"),
			})
		}()
		elapsed := <-aborted
		_, err = stream.CloseAndReceive()
		requireCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, attachmentIdleTimeout, elapsed)
	})
}

func TestJobArtifactBlockUploadIdleTimeout(t *testing.T) {
	forHTTPVersions(t, func(t *testing.T, h2 bool) {
		auth := mocks.NewAuthService(t)
		runners := mocks.NewRunnerService(t)
		jobArts := mocks.NewJobArtifactService(t)
		arts := mocks.NewArtifactService(t)
		aborted := make(chan time.Duration, 1)
		start := time.Now()
		jobArts.EXPECT().UploadJobArtifactBlock(mock.Anything, "job-tok", "job-1", int64(7), []byte("blk"), mock.Anything).
			RunAndReturn(func(_ context.Context, _ string, _ string, _ int64, _ []byte, r io.Reader) (int64, error) {
				_, err := io.Copy(io.Discard, r)
				aborted <- time.Since(start)
				return 0, err
			}).Once()

		ln := newPipeListener()
		var protocols http.Protocols
		protocols.SetHTTP1(!h2)
		protocols.SetUnencryptedHTTP2(h2)
		srv := &http.Server{Handler: New(Config{Auth: auth, Runner: runners, JobArtifacts: jobArts, Artifacts: arts}).Handler(), Protocols: &protocols}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial, Protocols: &protocols}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			transport.CloseIdleConnections()
		}()

		client := ermiteconnect.NewJobArtifactServiceClient(connect.NewClient(connecthttp.NewTransport(&http.Client{Transport: transport}, "http://ermite.test")))
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set("Authorization", "Bearer job-tok")
		stream, err := client.UploadJobArtifactBlock(ctx)
		require.NoError(t, err)
		go func() {
			_ = stream.Send(&pb.UploadJobArtifactBlockRequest{
				JobId:      "job-1",
				ArtifactId: 7,
				BlockId:    []byte("blk"),
				Data:       []byte("part"),
			})
		}()
		elapsed := <-aborted
		_, err = stream.CloseAndReceive()
		requireCode(t, connect.CodeDeadlineExceeded, err)
		assert.Equal(t, attachmentIdleTimeout, elapsed)
	})
}

func TestUnaryRPCBodyReadTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth := mocks.NewAuthService(t)
		repos := mocks.NewRepoService(t)
		ln := newPipeListener()
		srv := &http.Server{Handler: New(Config{Auth: auth, Repos: repos}).Handler()}
		go func() { _ = srv.Serve(ln) }()
		transport := &http.Transport{DialContext: ln.dial}
		defer func() {
			transport.CloseIdleConnections()
			assert.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context())))
			transport.CloseIdleConnections()
		}()

		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://ermite.test"+ermiteconnect.RepoServiceListReposProcedure, pr)
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = 64

		start := time.Now()
		go func() {
			_, _ = pw.Write([]byte(`{"`))
			// Stall without sending the rest of the body.
		}()
		resp, err := (&http.Client{Transport: transport}).Do(req)
		elapsed := time.Since(start)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.Equal(t, unaryBodyTimeout, elapsed)
		if err == nil {
			assert.NotEqual(t, http.StatusOK, resp.StatusCode)
		}
	})
}
