// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

const (
	DefaultAttachmentMax      int64 = 10 << 20
	DefaultAttachmentQuota    int64 = 500 << 20
	AttachmentPendingMax            = 24 * time.Hour
	AttachmentUnreferencedMax       = 7 * 24 * time.Hour
)

// Attachment is the metadata of an uploaded repository image.
type Attachment struct {
	ID          string
	RepoID      RepoID
	Repo        RepoName
	Name        string
	ContentType string
	Size        int64
	Digest      string
	Uploader    string
	CreatedAt   time.Time
}

// BlobKey uses the immutable repository ID so renames do not move images.
func (a Attachment) BlobKey() string { return "attachments/" + string(a.RepoID) + "/" + a.ID }

// Path returns the root-relative URL path of the attachment.
func (a Attachment) Path() string {
	return "/-/attachments/" + url.PathEscape(a.ID) + "/" + url.PathEscape(a.Name)
}

// MarkdownLink returns a paste-ready CommonMark image link. origin may be empty
// for a root-relative path.
func (a Attachment) MarkdownLink(origin string) string {
	return "![" + AttachmentMarkdownLabel(a.Name) + "](" + origin + a.Path() + ")"
}

// AttachmentMarkdownLabel makes a filename paste-ready as a CommonMark image
// label that MR and issue text accept unchanged: NFC, line and paragraph
// separators and bidirectional format characters replaced with U+FFFD, and
// ASCII punctuation escaped.
func AttachmentMarkdownLabel(name string) string {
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

// ValidateAttachmentName accepts the filename unchanged as a single path segment.
func ValidateAttachmentName(name string) error {
	if name == "" || name == "." || name == ".." || !utf8.ValidString(name) ||
		utf8.RuneCountInString(name) > 100 || strings.ContainsAny(name, `/\`) ||
		strings.ContainsFunc(name, unicode.IsControl) {
		return fmt.Errorf("%w: attachment name must be a basename of 1–100 characters without control characters", ErrInvalid)
	}
	return nil
}

// ValidateAttachmentSize distinguishes invalid declarations from file limits.
func ValidateAttachmentSize(size, limit int64) error {
	switch {
	case size < 1:
		return fmt.Errorf("%w: attachment size must be positive", ErrInvalid)
	case size > limit:
		return fmt.Errorf("%w: attachment size exceeds %d bytes", ErrResourceExhausted, limit)
	default:
		return nil
	}
}

// SniffAttachmentImage detects the media type from the first bytes of an image.
// This is the same PNG/JPEG/GIF/WebP allowlist as the repository file preview.
func SniffAttachmentImage(head []byte) (string, error) {
	switch mediaType := http.DetectContentType(head); mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return mediaType, nil
	default:
		return "", fmt.Errorf("%w: attachment must be PNG, JPEG, GIF or WebP", ErrInvalid)
	}
}

// ExtractAttachmentIDs returns the unique valid attachment IDs referenced via
// "/-/attachments/<id>/" in text, in order of first appearance.
func ExtractAttachmentIDs(text string) []string {
	const marker = "/-/attachments/"
	var ids []string
	var seen map[string]bool
	for rest := text; ; {
		i := strings.Index(rest, marker)
		if i < 0 {
			return ids
		}
		rest = rest[i+len(marker):]
		seg, after, ok := strings.Cut(rest, "/")
		if !ok {
			return ids
		}
		if id, err := ParseRepoID(seg); err == nil {
			s := string(id)
			if !seen[s] {
				if seen == nil {
					seen = map[string]bool{}
				}
				seen[s] = true
				ids = append(ids, s)
			}
			rest = after
			continue
		}
		// Keep the '/' so a following "/-/attachments/" marker is not split.
		rest = rest[len(seg):]
	}
}

// CheckAttachmentQuota checks a positive reservation against the remaining capacity.
func CheckAttachmentQuota(used, size, quota int64) error {
	if quota < used || size > quota-used {
		return ErrResourceExhausted
	}
	return nil
}
