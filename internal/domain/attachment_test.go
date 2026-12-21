// SPDX-License-Identifier: AGPL-3.0-or-later

package domain_test

import (
	"strings"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAttachmentImage(t *testing.T) {
	for media, head := range map[string]string{
		"image/png":  "\x89PNG\r\n\x1a\n",
		"image/jpeg": "\xff\xd8\xff",
		"image/gif":  "GIF89a",
		"image/webp": "RIFF\x00\x00\x00\x00WEBPVP8 ",
	} {
		t.Run(media, func(t *testing.T) {
			got, err := domain.SniffAttachmentImage([]byte(head))
			require.NoError(t, err)
			assert.Equal(t, media, got)
		})
	}
	for _, head := range []string{"", "plain text", "<svg xmlns=\"http://www.w3.org/2000/svg\"/>"} {
		_, err := domain.SniffAttachmentImage([]byte(head))
		require.ErrorIs(t, err, domain.ErrInvalid)
	}
}

func TestAttachmentMetadataValidation(t *testing.T) {
	for _, name := range []string{"", ".", "..", "a/b", `a\b`, "x\x00", "\xff", strings.Repeat("é", 101)} {
		require.ErrorIs(t, domain.ValidateAttachmentName(name), domain.ErrInvalid, "%q", name)
	}
	require.NoError(t, domain.ValidateAttachmentName(strings.Repeat("é", 100)))
	require.NoError(t, domain.ValidateAttachmentSize(1, domain.DefaultAttachmentMax))
	require.NoError(t, domain.ValidateAttachmentSize(domain.DefaultAttachmentMax, domain.DefaultAttachmentMax))
	require.ErrorIs(t, domain.ValidateAttachmentSize(0, domain.DefaultAttachmentMax), domain.ErrInvalid)
	require.ErrorIs(t, domain.ValidateAttachmentSize(domain.DefaultAttachmentMax+1, domain.DefaultAttachmentMax), domain.ErrResourceExhausted)
	assert.Equal(t, "attachments/repo-id/attachment-id", (domain.Attachment{RepoID: "repo-id", ID: "attachment-id"}).BlobKey())
}

func TestExtractAttachmentIDs(t *testing.T) {
	idA := string(domain.NewRepoID())
	idB := string(domain.NewRepoID())
	text := "See ![a](/-/attachments/" + idA + "/shot.png) and https://git.example/-/attachments/" + idB + "/x.gif and again /-/attachments/" + idA + "/shot.png and /-/attachments/not-hex/bad.png"
	assert.Equal(t, []string{idA, idB}, domain.ExtractAttachmentIDs(text))
	// A non-ID mention right before a real link must not swallow the leading '/'.
	assert.Equal(t, []string{idA}, domain.ExtractAttachmentIDs("mention /-/attachments/ and ![a](/-/attachments/"+idA+"/shot.png)"))
	assert.Equal(t, []string{idB}, domain.ExtractAttachmentIDs("/-/attachments/foo and /-/attachments/"+idB+"/x.gif"))
	assert.Empty(t, domain.ExtractAttachmentIDs("no links here"))
}
