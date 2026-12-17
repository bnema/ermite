// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/adapters/blobdisk"
	"bnema.dev/ermite/internal/adapters/eventbus"
	"bnema.dev/ermite/internal/adapters/kvstore"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
)

// An upload to the release of another repository gets the very response of an
// upload to a release that does not exist: the caller cannot tell whether the
// ID is used elsewhere.
func TestReleaseRPCUploadToAForeignReleaseIsNotFound(t *testing.T) {
	ctx := t.Context()
	store, err := kvstore.Open(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close(context.Background())) })
	at := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, n := range []string{"demo", "other"} {
		require.NoError(t, store.Create(ctx, domain.Repo{ID: domain.RepoID("id-" + n), Name: mustRepoName(t, n), Visibility: domain.VisibilityPublic, CreatedAt: at}))
	}
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(at).Maybe()
	reader := mocks.NewRepoReader(t)
	reader.EXPECT().ResolveRevision(mock.Anything, mock.Anything, mock.Anything).Return(domain.ResolvedRevision{}, domain.ErrNotFound).Maybe()
	svc := usecase.NewReleases(store.Releases(), blobdisk.New(t.TempDir()), store, reader, mocks.NewReleaseTagWriter(t), mocks.NewReleaseTagPushes(t), eventbus.New(), clock, ports.ReleaseLimits{})
	foreign, err := svc.CreateRelease(ctx, domain.Root(), mustRepoName(t, "other"), ports.CreateReleaseParams{Tag: "v1", Draft: true})
	require.NoError(t, err)

	auth := mocks.NewAuthService(t)
	auth.EXPECT().Authenticate(mock.Anything, "secret").Return(domain.Owner(), nil)
	srv := httptest.NewServer(New(Config{Releases: svc, Auth: auth, Sessions: mocks.NewSessionService(t)}).Handler())
	t.Cleanup(srv.Close)
	c := ermiteconnect.NewReleaseServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithReadMaxBytes(0))))
	upload := func(releaseID int64) *connect.Error {
		t.Helper()
		callCtx, info := connect.NewClientContext(ctx)
		info.RequestHeader().Set("Authorization", "Bearer secret")
		stream, err := c.UploadReleaseAsset(callCtx)
		require.NoError(t, err)
		require.NoError(t, stream.Send(&pb.UploadReleaseAssetRequest{Repo: "demo", ReleaseId: releaseID, Name: "a.bin", Size: 1, Data: []byte("x")}))
		_, err = stream.CloseAndReceive()
		var ce *connect.Error
		require.ErrorAs(t, err, &ce)
		return ce
	}
	got, missing := upload(foreign.ID), upload(foreign.ID+1000)
	require.Equal(t, connect.CodeNotFound, missing.Code())
	require.Equal(t, missing.Code(), got.Code())
	require.Equal(t, missing.Message(), got.Message())
	require.Equal(t, missing.Details(), got.Details())
}
