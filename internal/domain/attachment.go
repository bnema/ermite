// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	DefaultAttachmentMax   int64 = 10 << 20
	DefaultAttachmentQuota int64 = 500 << 20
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

// CheckAttachmentQuota checks a positive reservation against the remaining capacity.
func CheckAttachmentQuota(used, size, quota int64) error {
	if quota < used || size > quota-used {
		return ErrResourceExhausted
	}
	return nil
}
