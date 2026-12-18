// SPDX-License-Identifier: AGPL-3.0-or-later

package client_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/adapters/client"
)

// received is what the server saw of one upload.
type received struct {
	meta     *ermite.AttachmentMetadata
	chunks   []int
	data     []byte
	deadline bool
}

func recordUpload(got *received) func(context.Context, ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*ermite.UploadAttachmentResponse, error) {
	return func(ctx context.Context, st ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*ermite.UploadAttachmentResponse, error) {
		_, got.deadline = ctx.Deadline()
		for {
			msg, err := st.Receive()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return nil, err
			}
			if m := msg.GetMetadata(); m != nil {
				got.meta = m
				continue
			}
			got.chunks = append(got.chunks, len(msg.GetData()))
			got.data = append(got.data, msg.GetData()...)
		}
		return &ermite.UploadAttachmentResponse{Attachment: &ermite.Attachment{Id: "a1", Name: got.meta.GetName(), Markdown: "![x](u)"}}, nil
	}
}

func TestUploadAttachmentSendsMetadataThenChunks(t *testing.T) {
	var got received
	f := &fake{upload: recordUpload(&got)}
	c := start(t, f, client.Config{Token: "ermite_secret", Timeout: time.Millisecond})
	data := bytes.Repeat([]byte("0123456789abcdef"), (5<<20)/2/16) // 2.5 MiB
	path := filepath.Join(t.TempDir(), "shot.png")
	require.NoError(t, os.WriteFile(path, data, 0o600))

	a, err := c.UploadAttachment(t.Context(), "proj", path)
	require.NoError(t, err)
	assert.Equal(t, "a1", a.GetId())
	assert.Equal(t, "proj", got.meta.GetRepo())
	assert.Equal(t, "shot.png", got.meta.GetName(), "the base name")
	assert.EqualValues(t, len(data), got.meta.GetSize())
	assert.Equal(t, []int{1 << 20, 1 << 20, 1 << 19}, got.chunks)
	assert.Equal(t, data, got.data)
	assert.False(t, got.deadline, "the unary timeout does not bound the stream")
	assert.Equal(t, "Bearer ermite_secret", f.headers[0].Get("Authorization"))
}

func TestUploadAttachmentRefusesBadFilesLocally(t *testing.T) {
	f := &fake{upload: func(context.Context, ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*ermite.UploadAttachmentResponse, error) {
		t.Error("nothing is sent")
		return nil, connect.NewError(connect.CodeInternal, "")
	}}
	c := start(t, f, client.Config{})
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.png")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))

	_, err := c.UploadAttachment(t.Context(), "proj", filepath.Join(dir, "missing.png"))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = c.UploadAttachment(t.Context(), "proj", empty)
	require.ErrorIs(t, err, client.ErrEmptyFile)
}

func TestUploadAttachmentDescribesServerErrors(t *testing.T) {
	f := &fake{upload: func(_ context.Context, st ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*ermite.UploadAttachmentResponse, error) {
		if _, err := st.Receive(); err != nil {
			return nil, err
		}
		return nil, connect.NewError(connect.CodeInvalidArgument, "attachment is not a supported image")
	}}
	c := start(t, f, client.Config{Token: "ermite_secret"})
	path := filepath.Join(t.TempDir(), "notes.txt")
	require.NoError(t, os.WriteFile(path, []byte("text"), 0o600))
	_, err := c.UploadAttachment(t.Context(), "proj", path)
	require.Error(t, err)
	assert.Equal(t, "invalid request: attachment is not a supported image", err.Error())
	assert.NotContains(t, err.Error(), "ermite_secret")
}

// changedFile opens a file of 2 MiB + 10 bytes, takes its size, then lets
// change alter it before the upload reads it.
func changedFile(t *testing.T, change func(path string)) (*os.File, int64) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shot.png")
	require.NoError(t, os.WriteFile(path, bytes.Repeat([]byte("x"), 2<<20+10), 0o600))
	f, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	info, err := f.Stat()
	require.NoError(t, err)
	change(path)
	return f, info.Size()
}

func TestUploadAttachmentRefusesAFileThatGrew(t *testing.T) {
	var got received
	c := start(t, &fake{upload: recordUpload(&got)}, client.Config{})
	f, size := changedFile(t, func(path string) {
		w, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		require.NoError(t, err)
		_, err = w.Write([]byte("more"))
		require.NoError(t, err)
		require.NoError(t, w.Close())
	})
	_, err := client.UploadAttachmentFrom(t.Context(), c, "proj", "shot.png", f, size)
	require.ErrorIs(t, err, client.ErrChangedWhileRead)
	assert.Contains(t, err.Error(), "more than 2097162 bytes")
}

func TestUploadAttachmentRefusesAFileThatShrank(t *testing.T) {
	var got received
	c := start(t, &fake{upload: recordUpload(&got)}, client.Config{})
	f, size := changedFile(t, func(path string) { require.NoError(t, os.Truncate(path, 1<<20+5)) })
	_, err := client.UploadAttachmentFrom(t.Context(), c, "proj", "shot.png", f, size)
	require.ErrorIs(t, err, client.ErrChangedWhileRead)
	assert.Contains(t, err.Error(), "1048581 bytes instead of 2097162")
}
