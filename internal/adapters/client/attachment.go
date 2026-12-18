// SPDX-License-Identifier: AGPL-3.0-or-later

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"bnema.dev/ermite-api/gen/ermite"
)

// AttachmentChunk is the most image bytes one upload message carries.
const AttachmentChunk = 1 << 20

// ErrNotRegularFile marks an attachment path that is not a regular file.
var ErrNotRegularFile = errors.New("not a regular file")

// ErrEmptyFile marks an empty attachment file.
var ErrEmptyFile = errors.New("the file is empty")

// StatAttachment checks that path is a non-empty regular file and returns its
// size, so that a bad path is reported before anything is uploaded.
func StatAttachment(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return checkAttachmentInfo(info)
}

func checkAttachmentInfo(info os.FileInfo) (int64, error) {
	if !info.Mode().IsRegular() {
		return 0, ErrNotRegularFile
	}
	if info.Size() == 0 {
		return 0, ErrEmptyFile
	}
	return info.Size(), nil
}

// UploadAttachment uploads the image file at path to repo under its base
// name: the metadata first, then the bytes in chunks of at most
// AttachmentChunk. The stream is bounded by ctx only. Server errors are
// described; local errors are returned as they are.
func (c *Client) UploadAttachment(ctx context.Context, repo, path string) (*ermite.Attachment, error) {
	// O_NONBLOCK keeps a FIFO from blocking the open until a writer comes; the
	// opened file is then checked, so a path swapped after a caller's stat is
	// caught too. Symbolic links are followed, as for any path the user gives.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0) //nolint:gosec // a path supplied by the user
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size, err := checkAttachmentInfo(info)
	if err != nil {
		return nil, err
	}
	return c.uploadAttachmentFrom(ctx, repo, filepath.Base(path), f, size)
}

// uploadAttachmentFrom uploads size bytes of r to repo as name. r must hold
// exactly size bytes: more or fewer means the source changed while it was
// read, and the upload is abandoned. The stream is bounded by ctx only.
// Server errors are described; local errors are returned as they are.
func (c *Client) uploadAttachmentFrom(ctx context.Context, repo, name string, r io.Reader, size int64) (*ermite.Attachment, error) {
	// Cancellation aborts the stream on a local failure: the server then
	// keeps nothing.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err := c.Attachments().UploadAttachment(ctx)
	if err != nil {
		return nil, c.Describe(err)
	}
	err = stream.Send(&ermite.UploadAttachmentRequest{Part: &ermite.UploadAttachmentRequest_Metadata{
		Metadata: &ermite.AttachmentMetadata{Repo: repo, Name: name, Size: size},
	}})
	if err == nil {
		err = sendAttachmentData(stream, r, size)
		var local *localError
		if errors.As(err, &local) {
			return nil, local.err
		}
	}
	// CloseAndReceive exposes a server error even when Send returned EOF.
	res, closeErr := stream.CloseAndReceive()
	if closeErr != nil {
		err = closeErr
	}
	if err != nil {
		return nil, c.Describe(err)
	}
	return res.GetAttachment(), nil
}

// localError is a failure to read the file, as opposed to a send failure.
type localError struct{ err error }

func (e *localError) Error() string { return e.err.Error() }

// ErrChangedWhileRead marks a source whose length differs from the size
// announced to the server.
var ErrChangedWhileRead = errors.New("the file changed while it was read")

// sendAttachmentData sends exactly size bytes of r in chunks, then checks that
// r holds nothing more. A send error is returned as is: the server's answer
// explains it.
func sendAttachmentData(stream attachmentSender, r io.Reader, size int64) error {
	buf := make([]byte, AttachmentChunk)
	limited := io.LimitReader(r, size)
	var sent int64
	for {
		n, err := io.ReadFull(limited, buf)
		if n > 0 {
			if serr := stream.Send(&ermite.UploadAttachmentRequest{Part: &ermite.UploadAttachmentRequest_Data{Data: buf[:n]}}); serr != nil {
				return serr
			}
			sent += int64(n)
		}
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			break
		}
		if err != nil {
			return &localError{err}
		}
	}
	if sent != size {
		return &localError{fmt.Errorf("%w: %d bytes instead of %d", ErrChangedWhileRead, sent, size)}
	}
	var one [1]byte
	n, err := io.ReadFull(r, one[:])
	if n > 0 {
		return &localError{fmt.Errorf("%w: more than %d bytes", ErrChangedWhileRead, size)}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return &localError{err}
	}
	return nil
}

// attachmentSender is the part of the upload stream used to send.
type attachmentSender interface {
	Send(*ermite.UploadAttachmentRequest) error
}
