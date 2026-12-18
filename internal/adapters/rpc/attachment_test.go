// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/adapters/blobdisk"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func attachmentMetadata(name string, size int64) *pb.UploadAttachmentRequest {
	return &pb.UploadAttachmentRequest{Part: &pb.UploadAttachmentRequest_Metadata{Metadata: &pb.AttachmentMetadata{Repo: "demo", Name: name, Size: size}}}
}

func attachmentData(data []byte) *pb.UploadAttachmentRequest {
	return &pb.UploadAttachmentRequest{Part: &pb.UploadAttachmentRequest_Data{Data: data}}
}

func callAttachment(t *testing.T, cfg Config, token string, messages ...*pb.UploadAttachmentRequest) (*pb.UploadAttachmentResponse, error) {
	t.Helper()
	return callAttachmentWithOptions(t, cfg, token, nil, messages...)
}

func callAttachmentWithOptions(t *testing.T, cfg Config, token string, opts []connecthttp.Option, messages ...*pb.UploadAttachmentRequest) (*pb.UploadAttachmentResponse, error) {
	t.Helper()
	srv := httptest.NewUnstartedServer(New(cfg).Handler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := ermiteconnect.NewAttachmentServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, opts...)))
	ctx, info := connect.NewClientContext(t.Context())
	if token != "" {
		info.RequestHeader().Set("Authorization", "Bearer "+token)
	}
	stream, err := client.UploadAttachment(ctx)
	require.NoError(t, err)
	for _, msg := range messages {
		if stream.Send(msg) != nil {
			break
		}
	}
	return stream.CloseAndReceive()
}

func TestAttachmentRPCUploadProtocol(t *testing.T) {
	meta := attachmentMetadata("shot.gif", 6)
	gif := attachmentData([]byte("GIF89a"))
	for _, tc := range []struct {
		name          string
		messages      []*pb.UploadAttachmentRequest
		repo, reserve bool
		code          connect.Code
	}{
		{"empty", nil, false, false, connect.CodeInvalidArgument},
		{"data first", []*pb.UploadAttachmentRequest{gif}, false, false, connect.CodeInvalidArgument},
		{"unset first", []*pb.UploadAttachmentRequest{{}}, false, false, connect.CodeInvalidArgument},
		{"metadata repeated", []*pb.UploadAttachmentRequest{meta, gif, meta}, true, true, connect.CodeInvalidArgument},
		{"unset after metadata", []*pb.UploadAttachmentRequest{meta, {}}, true, true, connect.CodeInvalidArgument},
		{"bad filename", []*pb.UploadAttachmentRequest{attachmentMetadata("a/b", 6)}, true, false, connect.CodeInvalidArgument},
		{"zero size", []*pb.UploadAttachmentRequest{attachmentMetadata("shot.gif", 0)}, true, false, connect.CodeInvalidArgument},
		{"short body", []*pb.UploadAttachmentRequest{meta, attachmentData([]byte("GIF"))}, true, true, connect.CodeInvalidArgument},
		{"long body", []*pb.UploadAttachmentRequest{attachmentMetadata("shot.gif", 5), gif}, true, true, connect.CodeInvalidArgument},
		{"empty data", []*pb.UploadAttachmentRequest{meta, attachmentData(nil), gif}, true, true, connect.CodeInvalidArgument},
		{"chunk limit", []*pb.UploadAttachmentRequest{meta, attachmentData(make([]byte, attachmentChunkMax+1))}, true, true, connect.CodeInvalidArgument},
		{"transport limit", []*pb.UploadAttachmentRequest{meta, attachmentData(make([]byte, attachmentMaxRequestBytes+1))}, true, true, connect.CodeInvalidArgument},
		{"file limit", []*pb.UploadAttachmentRequest{attachmentMetadata("shot.gif", domain.DefaultAttachmentMax+1)}, true, false, connect.CodeResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := mocks.NewAuthService(t)
			auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
			repos, store, clock := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t)
			repo := domain.Repo{ID: "id-demo", Name: mustRepoName(t, "demo"), Visibility: domain.VisibilityPublic}
			if tc.repo {
				repos.EXPECT().Get(mock.Anything, repo.Name).Return(repo, nil).Once()
			}
			if tc.reserve {
				clock.EXPECT().Now().Return(time.Unix(42, 0).UTC()).Once()
				store.EXPECT().ReserveAttachment(mock.Anything, mock.Anything, domain.DefaultAttachmentQuota).Return(nil).Once()
				store.EXPECT().RefundAttachment(mock.Anything, repo.ID, mock.Anything).Return(nil).Once()
			}
			svc := usecase.NewAttachments(store, blobdisk.New(t.TempDir()), repos, clock, 0, 0)
			_, err := callAttachment(t, Config{Auth: auth, Attachments: svc}, "key", tc.messages...)
			requireCode(t, tc.code, err)
		})
	}
}

func TestAttachmentRPCUploadCodes(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		err         error
		code        connect.Code
	}{
		{"anonymous", "", nil, connect.CodeUnauthenticated},
		{"invalid token", "bad", nil, connect.CodeUnauthenticated},
		{"unreadable", "key", domain.ErrNotFound, connect.CodeNotFound},
		{"read only", "key", domain.ErrForbidden, connect.CodePermissionDenied},
		{"quota", "key", domain.ErrResourceExhausted, connect.CodeResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth, up := mocks.NewAuthService(t), mocks.NewAttachmentUploader(t)
			if tc.token == "bad" {
				auth.EXPECT().Authenticate(mock.Anything, "bad").Return(domain.Anonymous(), domain.ErrUnauthenticated).Once()
			}
			if tc.token == "key" {
				auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
				up.EXPECT().Upload(mock.Anything, domain.Root(), mustRepoName(t, "demo"), "shot.gif", int64(6), mock.Anything).Return(domain.Attachment{}, tc.err).Once()
			}
			_, err := callAttachment(t, Config{Auth: auth, Attachments: up}, tc.token, attachmentMetadata("shot.gif", 6))
			requireCode(t, tc.code, err)
		})
	}
}

func TestAttachmentRPCUploadResponse(t *testing.T) {
	auth, up := mocks.NewAuthService(t), mocks.NewAttachmentUploader(t)
	auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
	a := domain.Attachment{ID: "abcdef", Repo: mustRepoName(t, "demo"), Name: "a [b] (c).gif", Size: attachmentChunkMax, ContentType: "image/gif", CreatedAt: time.Unix(42, 0).UTC()}
	up.EXPECT().Upload(mock.Anything, domain.Root(), a.Repo, a.Name, a.Size, mock.Anything).RunAndReturn(func(_ context.Context, _ domain.Principal, _ domain.RepoName, _ string, _ int64, body io.Reader) (domain.Attachment, error) {
		n, err := io.Copy(io.Discard, body)
		assert.Equal(t, a.Size, n)
		return a, err
	}).Once()
	res, err := callAttachment(t, Config{Auth: auth, Attachments: up, AttachmentOrigin: "https://forge.example"}, "key", attachmentMetadata(a.Name, a.Size), attachmentData(make([]byte, attachmentChunkMax)))
	require.NoError(t, err)
	href := "https://forge.example/-/attachments/abcdef/a%20%5Bb%5D%20%28c%29.gif"
	assert.Equal(t, href, res.Attachment.Url)
	assert.Equal(t, `![a \[b\] \(c\)\.gif](`+href+`)`, res.Attachment.Markdown)
	assert.Equal(t, a.Name, res.Attachment.Name)
	assert.Equal(t, a.Repo.String(), res.Attachment.Repo)
	assert.Equal(t, a.CreatedAt, res.Attachment.CreatedAt.AsTime())
}

func TestAttachmentRPCProtoJSONChunkLimit(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		size       int
	}{
		{"maximum", "", attachmentChunkMax},
		{"over chunk maximum", "attachment chunk exceeds 1 MiB", attachmentChunkMax + 1},
		{"over transport maximum", "attachment message exceeds transport limit", attachmentMaxRequestBytes * 3 / 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth, up := mocks.NewAuthService(t), mocks.NewAttachmentUploader(t)
			auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
			a := domain.Attachment{ID: "image", Repo: mustRepoName(t, "demo"), Name: "shot.gif", Size: int64(tc.size)}
			up.EXPECT().Upload(mock.Anything, domain.Root(), a.Repo, a.Name, a.Size, mock.Anything).
				RunAndReturn(func(_ context.Context, _ domain.Principal, _ domain.RepoName, _ string, _ int64, body io.Reader) (domain.Attachment, error) {
					n, err := io.Copy(io.Discard, body)
					if tc.size <= attachmentChunkMax {
						assert.Equal(t, a.Size, n)
					}
					return a, err
				}).Once()
			res, err := callAttachmentWithOptions(t, Config{Auth: auth, Attachments: up}, "key", []connecthttp.Option{connecthttp.WithProtoJSON()}, attachmentMetadata(a.Name, a.Size), attachmentData(make([]byte, tc.size)))
			if tc.want != "" {
				requireCode(t, connect.CodeInvalidArgument, err)
				require.ErrorContains(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, a.Size, res.GetAttachment().GetSize())
		})
	}
}

// A failing cleanup after a rejected image keeps the primary error's code and
// leaks no storage detail to the client.
func TestAttachmentRPCCleanupFailure(t *testing.T) {
	auth := mocks.NewAuthService(t)
	auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
	repos, store, clock, blobs := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t), mocks.NewBlobStore(t)
	repo := domain.Repo{ID: "id-demo", Name: mustRepoName(t, "demo"), Visibility: domain.VisibilityPublic}
	repos.EXPECT().Get(mock.Anything, repo.Name).Return(repo, nil).Once()
	clock.EXPECT().Now().Return(time.Unix(42, 0).UTC()).Once()
	store.EXPECT().ReserveAttachment(mock.Anything, mock.Anything, domain.DefaultAttachmentQuota).Return(nil).Once()
	blobs.EXPECT().Delete(mock.Anything, mock.Anything).Return(errors.New("remove /srv/ermite/blobs/secret: permission denied")).Once()
	store.EXPECT().RefundAttachment(mock.Anything, repo.ID, mock.Anything).Return(nil).Once()
	svc := usecase.NewAttachments(store, blobs, repos, clock, 0, 0)
	_, err := callAttachment(t, Config{Auth: auth, Attachments: svc}, "key", attachmentMetadata("shot.gif", 6), attachmentData([]byte("<svg/>")))
	requireCode(t, connect.CodeInvalidArgument, err)
	assert.NotContains(t, err.Error(), "/srv/ermite")
	assert.NotContains(t, err.Error(), "permission denied")
}

// The paste-ready Markdown is accepted unchanged by MR text validation and
// issue normalization, whatever the filename holds; the name and the URL keep
// the original characters.
func TestAttachmentRPCMarkdownLabelRoundTrip(t *testing.T) {
	for _, name := range []string{
		"a [b] (c).gif",
		"line\u2028para\u2029.gif",
		"\u202egif.exe\u202c\u2066x\u2069\u200e\u200f\u061c\u202a\u202b\u202d\u2067\u2068.gif",
		"cafe\u0301 <\u0338.gif", // NFD: issue normalization composes it.
	} {
		t.Run(name, func(t *testing.T) {
			auth, up := mocks.NewAuthService(t), mocks.NewAttachmentUploader(t)
			auth.EXPECT().Authenticate(mock.Anything, "key").Return(domain.Root(), nil).Once()
			a := domain.Attachment{ID: "abcdef", Repo: mustRepoName(t, "demo"), Name: name, Size: 6, ContentType: "image/gif"}
			up.EXPECT().Upload(mock.Anything, domain.Root(), a.Repo, a.Name, a.Size, mock.Anything).Return(a, nil).Once()
			res, err := callAttachment(t, Config{Auth: auth, Attachments: up, AttachmentOrigin: "https://forge.example"}, "key", attachmentMetadata(a.Name, a.Size))
			require.NoError(t, err)
			got := res.GetAttachment()
			assert.Equal(t, name, got.GetName())
			assert.Equal(t, "https://forge.example/-/attachments/abcdef/"+url.PathEscape(name), got.GetUrl())
			md := got.GetMarkdown()
			assert.True(t, strings.HasSuffix(md, "]("+got.GetUrl()+")"), md)

			text, err := domain.ParsePlainText(md)
			require.NoError(t, err)
			assert.Equal(t, md, text.String())
			body, err := domain.ParseIssueBody(md)
			require.NoError(t, err)
			assert.Equal(t, md, body.String())
		})
	}
}
