// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build unix

package client_test

import (
	"context"
	"path/filepath"
	"syscall"
	"testing"

	"connectrpc.com/connect/v2"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/adapters/client"
)

// A FIFO without a writer and a directory are refused at once: the open does
// not wait for a writer and nothing is read or sent.
func TestUploadAttachmentRefusesFIFOAndDirectory(t *testing.T) {
	f := &fake{upload: func(context.Context, ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*ermite.UploadAttachmentResponse, error) {
		t.Error("nothing is sent")
		return nil, connect.NewError(connect.CodeInternal, "")
	}}
	c := start(t, f, client.Config{})
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe.png")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))

	_, err := c.UploadAttachment(t.Context(), "proj", fifo)
	require.ErrorIs(t, err, client.ErrNotRegularFile)
	_, err = client.StatAttachment(fifo)
	require.ErrorIs(t, err, client.ErrNotRegularFile)
	_, err = c.UploadAttachment(t.Context(), "proj", dir)
	require.ErrorIs(t, err, client.ErrNotRegularFile)
}
