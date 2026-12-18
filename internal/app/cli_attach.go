// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/adapters/client"
	"bnema.dev/ermite/internal/domain"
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
const attachHelp = "\n--attach FILE uploads an image (PNG, JPEG, GIF or WebP; repeatable) and appends its Markdown link\n" +
	"to the text, one per line after a blank line; the text with the links must fit the limit. On a\n" +
	"failure nothing is created except the images already uploaded, whose links are printed on stderr\n" +
	"for reuse. Needs a server with the attachments feature."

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

// uploadAttachments checks the server feature, then uploads every file in
// order. It stops at the first failure, naming the file. Callers run
// checkAttachments first, before any call; the upload checks the opened file
// again.
func uploadAttachments(ctx context.Context, c *client.Client, repo string, files []string) ([]*ermite.Attachment, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if err := requireFeature(ctx, c, client.FeatureAttachments, "cannot store image attachments"); err != nil {
		return nil, err
	}
	out := make([]*ermite.Attachment, 0, len(files))
	for _, f := range files {
		a, err := c.UploadAttachment(ctx, repo, f)
		if err != nil {
			return out, attachError(f, err)
		}
		out = append(out, a)
	}
	return out, nil
}

// reuseLinks prints the Markdown of the images uploaded before err on stderr,
// so that they can be pasted elsewhere, then returns err. Nothing is printed
// without err or without images.
func reuseLinks(cmd *cobra.Command, links []string, err error) error {
	if err == nil || len(links) == 0 {
		return err
	}
	w := cmd.ErrOrStderr()
	_, _ = fmt.Fprintln(w, "ermite: uploaded images, reuse them:")
	for _, l := range links {
		_, _ = fmt.Fprintln(w, clean(l))
	}
	return err
}

func markdownOf(atts []*ermite.Attachment) []string {
	out := make([]string, 0, len(atts))
	for _, a := range atts {
		out = append(out, a.GetMarkdown())
	}
	return out
}

// textLimit is the longest text a field accepts, measured as the server does.
type textLimit struct {
	field string
	max   int
	count func(string) int
}

var (
	issueBodyLimit     = textLimit{"body", domain.MaxIssueBodyLen, domain.IssueBodyLen}
	issueCommentLimit  = textLimit{"comment", domain.MaxIssueBodyLen, domain.IssueBodyLen}
	mrDescriptionLimit = textLimit{"description", domain.MaxTextLen, utf8.RuneCountInString}
	mrCommentLimit     = textLimit{"comment", domain.MaxTextLen, utf8.RuneCountInString}
)

// attachRun is the --attach of one command: it checks the text before any
// upload, uploads, checks the text with the links, and lists the uploaded
// links when a later step fails.
type attachRun struct {
	cmd   *cobra.Command
	files []string
	limit textLimit
	links []string
}

func newAttachRun(cmd *cobra.Command, files []string, limit textLimit) *attachRun {
	return &attachRun{cmd: cmd, files: files, limit: limit}
}

// check refuses, before any call, a file that cannot be uploaded or a text
// with no room left for the links: nothing is uploaded when the final text
// cannot fit. Without --attach it checks nothing: the server judges the text.
func (r *attachRun) check(text string) error {
	if len(r.files) == 0 {
		return nil
	}
	if err := checkAttachments(r.files); err != nil {
		return err
	}
	// The server refuses such text; refusing it here keeps images from
	// being uploaded for a text that cannot be sent.
	if !utf8.ValidString(text) {
		return fmt.Errorf("the %s is not valid UTF-8", r.limit.field)
	}
	n := r.limit.count(text)
	if n >= r.limit.max {
		return fmt.Errorf("the %s is %s characters, the limit is %s: no room for attachment links", r.limit.field, thousands(n), thousands(r.limit.max))
	}
	if least := n + minLinksLen(text, len(r.files)); least > r.limit.max {
		return fmt.Errorf("the %s is %s characters: with %s it would be at least %s, over %s",
			r.limit.field, thousands(n), linkCount(len(r.files)), thousands(least), thousands(r.limit.max))
	}
	return nil
}

// minLinkLen is a lower bound on the length of one attachment link: the
// server writes ![label](origin/-/attachments/id/name) with a label and a
// name of at least one character each, an id of at least one and an origin
// that is never empty, so the link is never shorter than this template.
const minLinkLen = 2 + len("![](/-/attachments/x/)")

// minLinksLen is the fewest characters files links add to text: each link,
// the line breaks between them and the blank line before them when text is
// not empty (see withAttachments).
func minLinksLen(text string, files int) int {
	if files == 0 {
		return 0
	}
	n := files*minLinkLen + files - 1
	if text != "" {
		n += len("\n\n")
	}
	return n
}

// linkCount is "1 attachment link" or "N attachment links".
func linkCount(n int) string {
	if n == 1 {
		return "1 attachment link"
	}
	return strconv.Itoa(n) + " attachment links"
}

// apply uploads the files and returns text with their links. It fails, listing
// the links already uploaded, when an upload fails or the text with the links
// is over the limit.
func (r *attachRun) apply(ctx context.Context, c *client.Client, repo, text string) (string, error) {
	if len(r.files) == 0 {
		return text, nil
	}
	atts, err := uploadAttachments(ctx, c, repo, r.files)
	r.links = append(r.links, markdownOf(atts)...)
	if err != nil {
		return "", r.fail(err)
	}
	out := withAttachments(text, atts)
	if n := r.limit.count(out); n > r.limit.max {
		return "", r.fail(fmt.Errorf("the %s with %s is %s characters, over %s", r.limit.field, linkCount(len(atts)), thousands(n), thousands(r.limit.max)))
	}
	return out, nil
}

// fail lists the uploaded links on stderr, then returns err (nil stays nil).
func (r *attachRun) fail(err error) error { return reuseLinks(r.cmd, r.links, err) }

// thousands writes n with comma separators: 10,120.
func thousands(n int) string {
	s := strconv.Itoa(n)
	for i := len(s) - 3; i > 0 && s[i-1] != '-'; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// withAttachments appends the Markdown of each attachment to text, one per
// line, after a blank line (no blank line when text is empty).
func withAttachments(text string, atts []*ermite.Attachment) string {
	if len(atts) == 0 {
		return text
	}
	links := strings.Join(markdownOf(atts), "\n")
	if text == "" {
		return links
	}
	return text + "\n\n" + links
}

func newAttachCmd(env *cliEnv) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "attach <repo> <file>...",
		Short: "Upload images and print their Markdown links",
		Long: "Upload images (PNG, JPEG, GIF or WebP, checked by the server) to a repository and print one\n" +
			"Markdown image link per file, in order, to paste into an issue, a merge request or a comment.\n" +
			"Stops at the first failure; the links of the images uploaded before it are printed on stderr.\n" +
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
			return reuseLinks(cmd, markdownOf(atts), err)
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
