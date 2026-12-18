// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"bnema.dev/ermite/internal/usecase"
	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func attachmentPrincipal(scopes ...domain.Scope) domain.Principal {
	return domain.TokenPrincipal(domain.Token{Scopes: scopes, BranchPrefixes: []string{"agent/"}})
}

func TestAttachmentUploadAuthorization(t *testing.T) {
	for _, tc := range []struct {
		name   string
		p      domain.Principal
		public bool
		want   error
	}{
		{"anonymous", domain.Principal{}, true, domain.ErrUnauthenticated},
		{"private issue writer without read", attachmentPrincipal(domain.ScopeIssueWrite), false, domain.ErrNotFound},
		{"public issue writer without read scope", attachmentPrincipal(domain.ScopeIssueWrite), true, domain.ErrResourceExhausted},
		{"public reader without write", attachmentPrincipal(domain.ScopeRepoRead), true, domain.ErrForbidden},
		{"read only", attachmentPrincipal(domain.ScopeRepoRead), false, domain.ErrForbidden},
		{"repo writer", attachmentPrincipal(domain.ScopeRepoRead, domain.ScopeRepoWrite), false, domain.ErrResourceExhausted},
		{"MR writer", attachmentPrincipal(domain.ScopeRepoRead, domain.ScopeMRWrite), false, domain.ErrResourceExhausted},
		{"issue writer", attachmentPrincipal(domain.ScopeRepoRead, domain.ScopeIssueWrite), false, domain.ErrResourceExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			repo := domain.Repo{ID: "id-tools", Name: name(t, "tools"), Visibility: domain.VisibilityPrivate}
			if tc.public {
				repo.Visibility = domain.VisibilityPublic
			}
			repos, store, clock := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t)
			if !tc.p.IsAnonymous() {
				repos.EXPECT().Get(ctx, repo.Name).Return(repo, nil).Once()
			}
			if tc.want == domain.ErrResourceExhausted {
				clock.EXPECT().Now().Return(now).Once()
				store.EXPECT().ReserveAttachment(ctx, mock.Anything, domain.DefaultAttachmentQuota).Return(tc.want).Once()
			}
			svc := usecase.NewAttachments(store, mocks.NewBlobStore(t), repos, clock, 0, 0)
			_, err := svc.Upload(ctx, tc.p, repo.Name, "shot.gif", 6, nil) // Reserve failure must not read the body.
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestAttachmentUploadBody(t *testing.T) {
	const gif = "GIF89a" + "original bytes"
	longGIF := gif + strings.Repeat("x", 512)
	streamErr := errors.New("stream failed with final bytes")
	for _, tc := range []struct {
		name, body                string
		size                      int64
		put, publish              bool
		publishErr, readErr, want error
	}{
		{"success", gif, int64(len(gif)), true, true, nil, nil, nil},
		{"success over 512 bytes", longGIF, int64(len(longGIF)), true, true, nil, nil, nil},
		{"short body with final read error", gif, int64(len(gif)), false, false, nil, streamErr, streamErr},
		{"long body with final read error", longGIF, int64(len(longGIF)), true, false, nil, streamErr, streamErr},
		{"EOF joined with an error after the body", gif, int64(len(gif)), true, false, nil, errors.Join(io.EOF, streamErr), streamErr},
		{"oversized body", gif, 6, true, false, nil, nil, domain.ErrInvalid},
		{"short body", gif, 512, false, false, nil, nil, domain.ErrInvalid},
		{"SVG", "<svg/>", 6, false, false, nil, nil, domain.ErrInvalid},
		{"publish fails", gif, int64(len(gif)), true, true, domain.ErrConflict, nil, domain.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testAttachmentUpload(t, tc.body, tc.size, tc.put, tc.publish, tc.publishErr, tc.readErr, tc.want)
			})
		})
	}
}

func testAttachmentUpload(t *testing.T, body string, size int64, put, publish bool, publishErr, readErr, want error) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	repo := domain.Repo{ID: "id-tools", Name: name(t, "tools"), Visibility: domain.VisibilityPrivate}
	repos, store, clock, blobs := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t), mocks.NewBlobStore(t)
	repos.EXPECT().Get(ctx, repo.Name).Return(repo, nil).Once()
	at := time.Now().UTC()
	clock.EXPECT().Now().Return(at).Once()
	var reserved domain.Attachment
	reserve := store.EXPECT().ReserveAttachment(ctx, mock.Anything, int64(2048)).Run(func(_ context.Context, a domain.Attachment, _ int64) {
		reserved = a
		assert.Len(t, a.ID, 32)
		assert.Equal(t, domain.Attachment{ID: a.ID, RepoID: repo.ID, Repo: repo.Name, Name: "shot.gif", Size: size, Uploader: domain.AuthorName(domain.Root()), CreatedAt: at}, a)
	}).Return(nil).Once()
	key := mock.MatchedBy(func(key string) bool { return reserved.ID != "" && key == reserved.BlobKey() })
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(body[:min(size, int64(len(body)))])))
	if put {
		blobs.EXPECT().Put(ctx, key, mock.Anything, size).RunAndReturn(func(_ context.Context, _ string, r io.Reader, _ int64) (ports.BlobInfo, error) {
			data := make([]byte, size)
			_, err := io.ReadFull(r, data)
			require.NoError(t, err)
			assert.Equal(t, body[:size], string(data))
			return ports.BlobInfo{Digest: digest}, nil
		}).NotBefore(reserve).Once()
	}
	if publish {
		store.EXPECT().PublishAttachment(ctx, mock.MatchedBy(func(a domain.Attachment) bool {
			return a.ID == reserved.ID && a.ContentType == "image/gif" && a.Digest == digest
		})).Run(func(context.Context, domain.Attachment) {
			if publishErr != nil {
				cancel()
			}
		}).Return(publishErr).Once()
	}
	if want != nil {
		expectAttachmentAbort(blobs, store, repo.ID, &reserved, key)
	}
	svc := usecase.NewAttachments(store, blobs, repos, clock, 1024, 2048)
	var source io.Reader = strings.NewReader(body)
	if readErr != nil {
		source = &attachmentFinalErrorReader{Reader: strings.NewReader(body), err: readErr}
	}
	got, err := svc.Upload(ctx, domain.Root(), repo.Name, "shot.gif", size, source)
	if want != nil {
		require.ErrorIs(t, err, want)
		return
	}
	require.NoError(t, err)
	reserved.ContentType, reserved.Digest = "image/gif", digest
	assert.Equal(t, reserved, got)
}

type attachmentFinalErrorReader struct {
	*strings.Reader
	err error
}

func (r *attachmentFinalErrorReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if errors.Is(r.err, io.EOF) {
		// The body ends normally; the probe after it gets EOF joined with an error.
		if n == 0 {
			return 0, r.err
		}
		return n, err
	}
	if n > 0 && r.Len() == 0 {
		return n, r.err
	}
	return n, err
}

func expectAttachmentAbort(blobs *mocks.BlobStore, store *mocks.AttachmentStore, id domain.RepoID, a *domain.Attachment, key any) {
	live := mock.MatchedBy(func(ctx context.Context) bool { return ctx.Err() == nil })
	deleted := blobs.EXPECT().Delete(live, key).Return(nil).Once()
	store.EXPECT().RefundAttachment(live, id, mock.MatchedBy(func(id string) bool { return id == a.ID })).Return(nil).NotBefore(deleted).Once()
}

func TestAttachmentGetVisibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		visibility domain.Visibility
		p          domain.Principal
		id         domain.RepoID
		want       error
	}{
		{"public", domain.VisibilityPublic, domain.Principal{}, "original", nil},
		{"private", domain.VisibilityPrivate, domain.Principal{}, "original", domain.ErrNotFound},
		{"private reader", domain.VisibilityPrivate, attachmentPrincipal(domain.ScopeRepoRead), "original", nil},
		{"replacement", domain.VisibilityPublic, domain.Root(), "replacement", domain.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			a := domain.Attachment{ID: "image", RepoID: "original", Repo: name(t, "renamed")}
			store, repos := mocks.NewAttachmentStore(t), mocks.NewRepoMetaStore(t)
			store.EXPECT().GetAttachment(ctx, a.ID).Return(a, nil).Once()
			repos.EXPECT().Get(ctx, a.Repo).Return(domain.Repo{ID: tc.id, Name: a.Repo, Visibility: tc.visibility}, nil).Once()
			got, err := usecase.NewAttachments(store, nil, repos, nil, 0, 0).Get(ctx, tc.p, a.ID)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, a, got)
		})
	}
}

// Cleanup failures after a rejected image are logged, never returned: the
// client keeps the primary error and sees no storage detail.
func TestAttachmentUploadCleanupFailure(t *testing.T) {
	var logs bytes.Buffer
	ctx := zerowrap.WithCtx(t.Context(), zerowrap.New(zerowrap.Config{Level: "info", Format: "json", Output: &logs}))
	repo := domain.Repo{ID: "id-tools", Name: name(t, "tools"), Visibility: domain.VisibilityPrivate}
	repos, store, clock, blobs := mocks.NewRepoMetaStore(t), mocks.NewAttachmentStore(t), mocks.NewClock(t), mocks.NewBlobStore(t)
	repos.EXPECT().Get(ctx, repo.Name).Return(repo, nil).Once()
	clock.EXPECT().Now().Return(now).Once()
	var reserved domain.Attachment
	store.EXPECT().ReserveAttachment(ctx, mock.Anything, domain.DefaultAttachmentQuota).Run(func(_ context.Context, a domain.Attachment, _ int64) { reserved = a }).Return(nil).Once()
	blobs.EXPECT().Delete(mock.Anything, mock.Anything).Return(errors.New("remove /srv/ermite/blobs/secret: permission denied")).Once()
	store.EXPECT().RefundAttachment(mock.Anything, repo.ID, mock.Anything).Return(errors.New("refund /srv/ermite/db: locked")).Once()

	_, err := usecase.NewAttachments(store, blobs, repos, clock, 0, 0).Upload(ctx, domain.Root(), repo.Name, "shot.gif", 6, strings.NewReader("<svg/>"))
	require.ErrorIs(t, err, domain.ErrInvalid)
	assert.NotContains(t, err.Error(), "/srv/ermite")
	out := logs.String()
	assert.Contains(t, out, "remove /srv/ermite/blobs/secret")
	assert.Contains(t, out, "refund /srv/ermite/db")
	assert.Contains(t, out, `"attachment_id":"`+reserved.ID+`"`)
	assert.Contains(t, out, `"repo_id":"id-tools"`)
}
