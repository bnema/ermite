// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"unicode"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"connectrpc.com/connect/v2"
	"golang.org/x/text/unicode/norm"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const attachmentChunkMax = 1 << 20

type attachmentService struct {
	uploader ports.AttachmentUploader
	origin   string
}

func (s *attachmentService) UploadAttachment(ctx context.Context, stream ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*pb.UploadAttachmentResponse, error) {
	p := caller(ctx)
	if p.IsAnonymous() {
		return nil, connectError(ctx, domain.ErrUnauthenticated)
	}
	deadline := attachmentDeadlineFrom(ctx)
	msg, err := receiveAttachmentMessage(stream, deadline)
	if errors.Is(err, io.EOF) {
		return nil, connectError(ctx, attachmentMetadataRequired())
	}
	if err != nil {
		return nil, connectError(ctx, err)
	}
	meta := msg.GetMetadata()
	if meta == nil {
		return nil, connectError(ctx, attachmentMetadataRequired())
	}
	repo, err := repoOf(meta.GetRepo())
	if err != nil {
		return nil, connectError(ctx, err)
	}
	a, err := s.uploader.Upload(ctx, p, repo, meta.GetName(), meta.GetSize(), &attachmentChunks{stream: stream, deadline: deadline})
	if err != nil {
		return nil, connectError(ctx, err)
	}
	return &pb.UploadAttachmentResponse{Attachment: s.message(a)}, nil
}

// The transport also caps messages, including ones too large to decode.
// Each message received gives the client a new idle period.
func receiveAttachmentMessage(stream ermiteconnect.AttachmentServiceUploadAttachmentServerStream, deadline *attachmentDeadline) (*pb.UploadAttachmentRequest, error) {
	msg, err := stream.Receive()
	if connect.CodeOf(err) == connect.CodeResourceExhausted {
		return nil, fmt.Errorf("%w: attachment message exceeds transport limit", domain.ErrInvalid)
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return nil, fmt.Errorf("attachment upload timed out: %w", context.DeadlineExceeded)
	}
	if err != nil {
		return nil, err
	}
	if err := deadline.extend(); err != nil {
		return nil, fmt.Errorf("extend attachment read deadline: %w", err)
	}
	return msg, nil
}

func attachmentMetadataRequired() error {
	return fmt.Errorf("%w: first attachment message must contain metadata", domain.ErrInvalid)
}

type attachmentChunks struct {
	stream   ermiteconnect.AttachmentServiceUploadAttachmentServerStream
	deadline *attachmentDeadline
	buf      []byte
}

func (r *attachmentChunks) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.buf) == 0 {
		msg, err := receiveAttachmentMessage(r.stream, r.deadline)
		if errors.Is(err, io.EOF) {
			return 0, io.EOF
		}
		if err != nil {
			return 0, err
		}
		data, ok := msg.GetPart().(*pb.UploadAttachmentRequest_Data)
		if !ok {
			return 0, fmt.Errorf("%w: expected attachment data after metadata", domain.ErrInvalid)
		}
		if len(data.Data) == 0 {
			// An empty message would extend the idle deadline without progress.
			return 0, fmt.Errorf("%w: attachment data message is empty", domain.ErrInvalid)
		}
		if len(data.Data) > attachmentChunkMax {
			return 0, fmt.Errorf("%w: attachment chunk exceeds 1 MiB", domain.ErrInvalid)
		}
		r.buf = data.Data
	}
	n := copy(p, r.buf)
	r.buf = r.buf[n:]
	return n, nil
}

func (s *attachmentService) message(a domain.Attachment) *pb.Attachment {
	href := s.origin + "/-/attachments/" + url.PathEscape(a.ID) + "/" + url.PathEscape(a.Name)
	return &pb.Attachment{Id: a.ID, Repo: a.Repo.String(), Name: a.Name, ContentType: a.ContentType, Size: a.Size, CreatedAt: timestamppb.New(a.CreatedAt), Url: href, Markdown: "![" + markdownLabel(a.Name) + "](" + href + ")"}
}

// markdownLabel makes a filename paste-ready as a CommonMark image label that
// MR and issue text accept unchanged: NFC, line and paragraph separators and
// bidirectional format characters replaced with U+FFFD, and punctuation that
// CommonMark could interpret escaped. The stored name and the URL keep the
// original name.
func markdownLabel(name string) string {
	var label strings.Builder
	for _, r := range norm.NFC.String(name) {
		switch {
		case r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Bidi_Control, r):
			r = unicode.ReplacementChar
		case r >= '!' && r <= '~' && !unicode.IsLetter(r) && !unicode.IsDigit(r):
			label.WriteByte('\\')
		}
		label.WriteRune(r)
	}
	return label.String()
}
