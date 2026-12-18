// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/adapters/client"
)

// jsonAttachment is the stable JSON shape of an uploaded image.
type jsonAttachment struct {
	ID          string      `json:"id"`
	Repo        string      `json:"repo"`
	Name        string      `json:"name"`
	ContentType string      `json:"content_type" help:"detected from the bytes: image/png, image/jpeg, image/gif or image/webp"`
	Size        int64       `json:"size" help:"bytes"`
	CreatedAt   jsonInstant `json:"created_at"`
	URL         string      `json:"url" help:"full web URL of the image"`
	Markdown    string      `json:"markdown" help:"ready-to-paste image link"`
}

func toJSONAttachment(a *ermite.Attachment) jsonAttachment {
	return jsonAttachment{
		ID: a.GetId(), Repo: a.GetRepo(), Name: a.GetName(), ContentType: a.GetContentType(), Size: a.GetSize(),
		CreatedAt: jsonTime(a.GetCreatedAt()), URL: a.GetUrl(), Markdown: a.GetMarkdown(),
	}
}

// attachHelp completes the long help of a command with --attach.
const attachHelp = "\n--attach FILE uploads an image (PNG, JPEG, GIF or WebP; repeatable) before anything is created and\n" +
	"appends its Markdown link to the text, one per line after a blank line. A failed upload creates\n" +
	"nothing. Needs a server with the attachments feature."

// addAttachFlag adds the repeatable --attach flag.
func addAttachFlag(cmd *cobra.Command) *[]string {
	var files []string
	cmd.Flags().StringArrayVar(&files, "attach", nil, "upload this image and append its Markdown link (repeatable)")
	_ = cmd.MarkFlagFilename("attach", "png", "jpg", "jpeg", "gif", "webp")
	return &files
}

// checkAttachments refuses a file that cannot be uploaded, before any call.
func checkAttachments(files []string) error {
	for _, f := range files {
		if _, err := client.StatAttachment(f); err != nil {
			return attachError(f, err)
		}
	}
	return nil
}

func attachError(file string, err error) error {
	return fmt.Errorf("attach %s: %w", clean(file), err)
}

// uploadAttachments checks the files and the server feature, then uploads
// every file in order. It stops at the first failure, naming the file.
func uploadAttachments(ctx context.Context, c *client.Client, repo string, files []string) ([]*ermite.Attachment, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := checkAttachments(files); err != nil {
		return nil, err
	}
	if err := requireFeature(ctx, c, client.FeatureAttachments, "cannot store image attachments"); err != nil {
		return nil, err
	}
	out := make([]*ermite.Attachment, 0, len(files))
	for _, f := range files {
		a, err := c.UploadAttachment(ctx, repo, f)
		if err != nil {
			return nil, attachError(f, err)
		}
		out = append(out, a)
	}
	return out, nil
}

// withAttachments appends the Markdown of each attachment to text, one per
// line, after a blank line (no blank line when text is empty).
func withAttachments(text string, atts []*ermite.Attachment) string {
	if len(atts) == 0 {
		return text
	}
	lines := make([]string, 0, len(atts))
	for _, a := range atts {
		lines = append(lines, a.GetMarkdown())
	}
	links := strings.Join(lines, "\n")
	if text == "" {
		return links
	}
	return text + "\n\n" + links
}

// attachText uploads files and returns text with their links; text is
// unchanged without files.
func attachText(ctx context.Context, c *client.Client, repo, text string, files []string) (string, error) {
	atts, err := uploadAttachments(ctx, c, repo, files)
	if err != nil {
		return "", err
	}
	return withAttachments(text, atts), nil
}

func newAttachCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach <repo> <file>...",
		Short: "Upload images and print their Markdown links",
		Long: "Upload images (PNG, JPEG, GIF or WebP, checked by the server) to a repository and print one\n" +
			"Markdown image link per file, in order, to paste into an issue, a merge request or a comment.\n" +
			"An image no text references is deleted after 7 days. Stops at the first failure.\n" +
			"Needs repo:write, mr:write or issue:write on the repository and a server with the attachments\n" +
			"feature. `--attach FILE` on issue create|comment and mr create|comment uploads and appends in one step.\n" +
			jsonFieldsHelp("an attachment", jsonAttachment{}) + "\n--json prints an array of attachments.",
		Args:              cobra.MinimumNArgs(2),
		ValidArgsFunction: completeAttachArgs(env),
	}
	asJSON := addJSONFlag(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if err := checkAttachments(args[1:]); err != nil {
			return err
		}
		c, err := env.client(cmd)
		if err != nil {
			return err
		}
		atts, err := uploadAttachments(env.ctx(cmd), c, args[0], args[1:])
		if err != nil {
			return err
		}
		if *asJSON {
			out := make([]jsonAttachment, 0, len(atts))
			for _, a := range atts {
				out = append(out, toJSONAttachment(a))
			}
			return writeJSON(cmd.OutOrStdout(), out)
		}
		for _, a := range atts {
			if _, err := fmt.Fprintln(cmd.OutOrStdout(), clean(a.GetMarkdown())); err != nil {
				return err
			}
		}
		return nil
	}
	return cmd
}

// completeAttachArgs completes the repository, then files.
func completeAttachArgs(env *cliEnv) func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		if len(args) == 0 {
			return repoNames(env, cmd, toComplete), cobra.ShellCompDirectiveNoFileComp
		}
		return nil, cobra.ShellCompDirectiveDefault
	}
}
