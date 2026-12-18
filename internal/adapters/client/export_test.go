// SPDX-License-Identifier: AGPL-3.0-or-later

package client

import (
	"context"
	"io"

	"bnema.dev/ermite-api/gen/ermite"
)

// UploadAttachmentFrom exposes uploadAttachmentFrom to the external tests,
// which feed it files that change after their size was taken.
func UploadAttachmentFrom(ctx context.Context, c *Client, repo, name string, r io.Reader, size int64) (*ermite.Attachment, error) {
	return c.uploadAttachmentFrom(ctx, repo, name, r, size)
}
