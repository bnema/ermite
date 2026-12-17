// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"unicode"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"connectrpc.com/connect/v2"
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
	msg, err := receiveAttachmentMessage(stream)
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
	a, err := s.uploader.Upload(ctx, p, repo, meta.GetName(), meta.GetSize(), &attachmentChunks{stream: stream})
	if err != nil {
		return nil, connectError(ctx, err)
	}
	return &pb.UploadAttachmentResponse{Attachment: s.message(a)}, nil
}

// The transport also caps messages, including ones too large to decode.
func receiveAttachmentMessage(stream ermiteconnect.AttachmentServiceUploadAttachmentServerStream) (*pb.UploadAttachmentRequest, error) {
	msg, err := stream.Receive()
	if connect.CodeOf(err) == connect.CodeResourceExhausted {
		return nil, fmt.Errorf("%w: attachment message exceeds transport limit", domain.ErrInvalid)
	}
	return msg, err
}

func attachmentMetadataRequired() error {
	return fmt.Errorf("%w: first attachment message must contain metadata", domain.ErrInvalid)
}

type attachmentChunks struct {
	stream ermiteconnect.AttachmentServiceUploadAttachmentServerStream
	buf    []byte
}

func (r *attachmentChunks) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.buf) == 0 {
		msg, err := receiveAttachmentMessage(r.stream)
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
	// Escape punctuation that can be interpreted inside a CommonMark label.
	var label strings.Builder
	for _, r := range a.Name {
		if r >= '!' && r <= '~' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			label.WriteByte('\\')
		}
		label.WriteRune(r)
	}
	return &pb.Attachment{Id: a.ID, Repo: a.Repo.String(), Name: a.Name, ContentType: a.ContentType, Size: a.Size, CreatedAt: timestamppb.New(a.CreatedAt), Url: href, Markdown: "![" + label.String() + "](" + href + ")"}
}
