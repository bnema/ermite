// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"bytes"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite/internal/adapters/client"
	"bnema.dev/ermite/internal/domain"
)

// attachmentLink matches the Markdown link of an uploaded image.
var attachmentLink = regexp.MustCompile(`!\[[^\]]*\]\((http://example\.test/-/attachments/[^)]+)\)`)

// writePNG writes a w×h PNG of noise in dir and returns its path and bytes.
// Noise does not compress: 1100×300 is larger than one upload chunk.
func writePNG(t *testing.T, dir, name string, w, h int) (string, []byte) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range img.Pix {
		img.Pix[i] = byte(rng.Uint32())
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, buf.Bytes(), 0o600))
	return path, buf.Bytes()
}

// fetchAttachment downloads an attachment link from the harness anonymously.
func fetchAttachment(t *testing.T, h *harness, link string) (int, []byte) {
	t.Helper()
	u, err := url.Parse(link)
	require.NoError(t, err)
	resp, err := http.Get(h.url(u.EscapedPath()))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, body
}

type attachmentOut struct {
	ID          string  `json:"id"`
	Repo        string  `json:"repo"`
	Name        string  `json:"name"`
	ContentType string  `json:"content_type"`
	Size        int64   `json:"size"`
	CreatedAt   *string `json:"created_at"`
	URL         string  `json:"url"`
	Markdown    string  `json:"markdown"`
}

// Upload, then issue create with an attachment read with a body on stdin: the
// body ends with the Markdown and the image is served.
func TestAttachIssueCreateCLIEndToEnd(t *testing.T) {
	r := newMRRig(t, domain.VisibilityPublic)
	env := envFor(r.srv.URL)
	env[client.EnvToken] = adminToken
	runCLI(t, env, "", "repo", "edit", "proj", "--issues", "owner").ok(t)
	dir := t.TempDir()
	big, bigData := writePNG(t, dir, "big shot.png", 1100, 300)
	require.Greater(t, len(bigData), client.AttachmentChunk, "the upload spans several chunks")
	small, smallData := writePNG(t, dir, "small.png", 4, 4)

	res := runCLI(t, env, "It crashes.\n", "issue", "create", "proj", "--title", "Crash", "--body-file", "-",
		"--attach", big, "--attach", small, "--json").ok(t)
	issue := decode[issueOut](t, res.stdout)
	lines := strings.Split(issue.Body, "\n")
	require.Len(t, lines, 4, issue.Body)
	assert.Equal(t, []string{"It crashes.", ""}, lines[:2])
	links := attachmentLink.FindAllStringSubmatch(issue.Body, -1)
	require.Len(t, links, 2)
	assert.Equal(t, links[0][0], lines[2])
	assert.Equal(t, links[1][0], lines[3])
	assert.Contains(t, lines[2], "big%20shot.png")

	code, got := fetchAttachment(t, r.harness, links[0][1])
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, bigData, got)
	code, got = fetchAttachment(t, r.harness, links[1][1])
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, smallData, got)

	// Without a body, the link is the whole body.
	res = runCLI(t, env, "", "issue", "create", "proj", "--title", "Only an image", "--attach", small, "--json").ok(t)
	body := decode[issueOut](t, res.stdout).Body
	assert.Regexp(t, `^!\[small\\\.png\]\(http://example\.test/-/attachments/[^)]+/small\.png\)$`, body)

	// issue comment with -m - from standard input.
	res = runCLI(t, env, "See this.\n", "issue", "comment", "proj", "2", "-m", "-", "--attach", small, "--json").ok(t)
	text := decode[issueCommentOut](t, res.stdout).Text
	assert.Regexp(t, `^See this\.\n\n!\[small\\\.png\]\(http://example\.test/-/attachments/`, text)
}

// A missing file and a refused non-image create nothing, name the file and
// never print the token.
func TestAttachFailuresCreateNothingCLIEndToEnd(t *testing.T) {
	r := newMRRig(t, domain.VisibilityPublic)
	secret := r.token([]domain.Scope{domain.ScopeRepoRead, domain.ScopeIssueWrite, domain.ScopeMRWrite})
	env := envFor(r.srv.URL)
	env[client.EnvToken] = secret
	adminEnv := envFor(r.srv.URL)
	adminEnv[client.EnvToken] = adminToken
	runCLI(t, adminEnv, "", "repo", "edit", "proj", "--issues", "owner").ok(t)
	dir := t.TempDir()
	img, _ := writePNG(t, dir, "ok.png", 2, 2)
	text := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.WriteFile(text, []byte("just some text\n"), 0o600))
	missing := filepath.Join(dir, "gone.png")

	res := runCLI(t, env, "", "issue", "create", "proj", "--title", "T", "--attach", img, "--attach", missing)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "gone.png")
	assert.NotContains(t, res.err.Error()+res.stderr, secret)

	res = runCLI(t, env, "", "issue", "create", "proj", "--title", "T", "--attach", img, "--attach", text)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "notes.txt")
	assert.Contains(t, res.err.Error(), "invalid request")
	assert.NotContains(t, res.err.Error()+res.stderr, secret)

	res = runCLI(t, env, "", "mr", "create", "proj", "--source", "feat", "--title", "T", "--attach", text)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "notes.txt")

	list := decode[[]issueOut](t, runCLI(t, adminEnv, "", "issue", "list", "proj", "--state", "all", "--json").ok(t).stdout)
	assert.Empty(t, list, "no issue was created")
	mrs := decode[[]mrOut](t, runCLI(t, adminEnv, "", "mr", "list", "proj", "--state", "all", "--json").ok(t).stdout)
	assert.Empty(t, mrs, "no merge request was created")

	// Through the binary: one error line, naming the file.
	stdout, stderr, code := runBinary(t, []string{client.EnvURL + "=" + r.srv.URL, client.EnvToken + "=" + secret},
		"attach", "proj", text)
	assert.Empty(t, stdout)
	requireOneLineError(t, stderr, code, "notes.txt")
	assert.NotContains(t, stderr, secret)
}

// mr create and mr comment --attach, and `ermite attach --json`.
func TestAttachMRAndStandaloneCLIEndToEnd(t *testing.T) {
	r := newMRRig(t, domain.VisibilityPublic)
	env := envFor(r.srv.URL)
	env[client.EnvToken] = adminToken
	dir := t.TempDir()
	img, data := writePNG(t, dir, "diagram.png", 3, 3)

	res := runCLI(t, env, "", "mr", "create", "proj", "--source", "feat", "--title", "Change", "--attach", img, "--json").ok(t)
	assert.Regexp(t, `^!\[diagram\\\.png\]\(http://example\.test/-/attachments/`, decode[mrOut](t, res.stdout).Description)

	res = runCLI(t, env, "Looks off.\n", "mr", "comment", "proj", "1", "-m", "-", "--attach", img, "--attach", img, "--json").ok(t)
	cm := decode[jsonComment](t, res.stdout)
	lines := strings.Split(cm.Text, "\n")
	require.Len(t, lines, 4, cm.Text)
	assert.Equal(t, "Looks off.", lines[0])
	assert.Empty(t, lines[1])
	assert.Regexp(t, attachmentLink, lines[2])
	assert.Regexp(t, attachmentLink, lines[3])
	assert.NotEqual(t, lines[2], lines[3], "each upload is a new attachment")

	res = runCLI(t, env, "", "attach", "proj", img, img, "--json").ok(t)
	assert.Equal(t, []string{"content_type", "created_at", "id", "markdown", "name", "repo", "size", "url"},
		keys(t, strings.TrimSpace(res.stdout)[1:strings.Index(res.stdout, "}")+1]))
	atts := decode[[]attachmentOut](t, res.stdout)
	require.Len(t, atts, 2)
	a := atts[0]
	assert.Equal(t, "proj", a.Repo)
	assert.Equal(t, "diagram.png", a.Name)
	assert.Equal(t, "image/png", a.ContentType)
	assert.EqualValues(t, len(data), a.Size)
	assert.NotNil(t, a.CreatedAt)
	assert.Equal(t, "http://example.test/-/attachments/"+a.ID+"/diagram.png", a.URL)
	assert.Equal(t, `![diagram\.png](`+a.URL+")", a.Markdown, "the server escapes the name")
	code, got := fetchAttachment(t, r.harness, a.URL)
	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, data, got)

	res = runCLI(t, env, "", "attach", "proj", img).ok(t)
	assert.Regexp(t, `^!\[diagram\\\.png\]\(http://example\.test/-/attachments/[^)]+/diagram\.png\)\n$`, res.stdout)
}

// A server without the attachments feature is refused before any upload or
// creation.
func TestAttachNeedsFeature(t *testing.T) {
	f := versionFake(client.FeatureIssues, client.FeatureMergeRequests)
	f.createIssue = func(*ermite.CreateIssueRequest) (*ermite.CreateIssueResponse, error) {
		t.Error("the issue must not be created")
		return &ermite.CreateIssueResponse{}, nil
	}
	url := f.serve(t)
	img, _ := writePNG(t, t.TempDir(), "a.png", 1, 1)
	for _, args := range [][]string{
		{"issue", "create", "proj", "--title", "T", "--attach", img},
		{"issue", "comment", "proj", "2", "-m", "x", "--attach", img},
		{"mr", "create", "proj", "--source", "feat", "--title", "T", "--attach", img},
		{"mr", "comment", "proj", "1", "-m", "x", "--attach", img},
		{"attach", "proj", img},
	} {
		res := runCLI(t, envFor(url), "", args...)
		require.Error(t, res.err, args)
		assert.Equal(t, "the server does not support attachments, so it cannot store image attachments (upgrade the server, see `ermite version`)", res.err.Error(), args)
	}
	calls, _ := f.snapshot()
	for _, c := range calls {
		assert.Equal(t, "GetVersion", c, "only the features are read")
	}
}

func TestWithAttachments(t *testing.T) {
	a := []*ermite.Attachment{{Markdown: "![a](u1)"}, {Markdown: "![b](u2)"}}
	assert.Equal(t, "body", withAttachments("body", nil))
	assert.Equal(t, "body\n\n![a](u1)\n![b](u2)", withAttachments("body", a))
	assert.Equal(t, "![a](u1)\n![b](u2)", withAttachments("", a))
}

// reusedLinks returns the links listed on stderr after "uploaded images, reuse
// them:", or nil when the notice is missing.
func reusedLinks(stderr string) []string {
	_, after, ok := strings.Cut(stderr, "ermite: uploaded images, reuse them:\n")
	if !ok {
		return nil
	}
	return strings.Split(strings.TrimRight(after, "\n"), "\n")
}

// A body that leaves room for the shortest possible link passes the check
// before the upload, then fails with the real link, which stderr lists for
// reuse; nothing is created. A body at the limit, or one without room for the
// links, is refused before any upload.
func TestAttachTextLimitCLIEndToEnd(t *testing.T) {
	r := newMRRig(t, domain.VisibilityPublic)
	env := envFor(r.srv.URL)
	env[client.EnvToken] = adminToken
	runCLI(t, env, "", "repo", "edit", "proj", "--issues", "owner").ok(t)
	img, _ := writePNG(t, t.TempDir(), "shot.png", 2, 2)

	// One link and the blank line before it: the room the check reserves.
	room := minLinkLen + 2
	fits := strings.Repeat("é", domain.MaxIssueBodyLen-room)
	res := runCLI(t, env, fits, "issue", "create", "proj", "--title", "T", "--body-file", "-", "--attach", img)
	require.Error(t, res.err)
	assert.Regexp(t, `^the body with 1 attachment link is 10,\d{3} characters, over 10,000$`, res.err.Error())
	links := reusedLinks(res.stderr)
	require.Len(t, links, 1, res.stderr)
	assert.Regexp(t, attachmentLink, links[0])
	code, _ := fetchAttachment(t, r.harness, attachmentLink.FindStringSubmatch(links[0])[1])
	assert.Equal(t, http.StatusOK, code, "the listed image exists")

	for body, want := range map[string]string{
		strings.Repeat("é", domain.MaxIssueBodyLen):        "the body is 10,000 characters, the limit is 10,000: no room for attachment links",
		strings.Repeat("é", domain.MaxIssueBodyLen-room+1): "the body is 9,975 characters: with 1 attachment link it would be at least 10,001, over 10,000",
		strings.Repeat("é", domain.MaxIssueBodyLen+1):      "the body is 10,001 characters, the limit is 10,000: no room for attachment links",
	} {
		res = runCLI(t, env, body, "issue", "create", "proj", "--title", "T", "--body-file", "-", "--attach", img)
		require.Error(t, res.err)
		assert.Equal(t, want, res.err.Error())
		assert.Nil(t, reusedLinks(res.stderr), "nothing was uploaded")
	}

	// Two links: the room is two links, the line break between them and the
	// blank line.
	desc := strings.Repeat("a", domain.MaxTextLen-2*minLinkLen-1-2)
	res = runCLI(t, env, desc, "mr", "create", "proj", "--source", "feat", "--title", "T", "--description-file", "-", "--attach", img, "--attach", img)
	require.Error(t, res.err)
	assert.Regexp(t, `^the description with 2 attachment links is 8,\d{3} characters, over 8,000$`, res.err.Error())
	assert.Len(t, reusedLinks(res.stderr), 2)
	res = runCLI(t, env, desc+"a", "mr", "create", "proj", "--source", "feat", "--title", "T", "--description-file", "-", "--attach", img, "--attach", img)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "with 2 attachment links it would be at least 8,001, over 8,000")
	assert.Nil(t, reusedLinks(res.stderr), "nothing was uploaded")

	assert.Empty(t, decode[[]issueOut](t, runCLI(t, env, "", "issue", "list", "proj", "--state", "all", "--json").ok(t).stdout))
	assert.Empty(t, decode[[]mrOut](t, runCLI(t, env, "", "mr", "list", "proj", "--state", "all", "--json").ok(t).stdout))
}

func TestMinLinksLen(t *testing.T) {
	assert.Equal(t, 24, minLinkLen)
	assert.Zero(t, minLinksLen("text", 0))
	assert.Equal(t, 24, minLinksLen("", 1))
	assert.Equal(t, 26, minLinksLen("text", 1))
	assert.Equal(t, 24+1+24+2, minLinksLen("text", 2))
	short := []*ermite.Attachment{{Markdown: "![a](http://h/-/attachments/x/a)"}}
	assert.GreaterOrEqual(t, len(withAttachments("t", short))-1, minLinksLen("t", 1), "a real short link is not shorter")
}

// A comment on an unknown issue fails after the uploads: the error is the
// server's and stderr lists the uploaded links.
func TestAttachUnknownIssueListsLinksCLIEndToEnd(t *testing.T) {
	r := newMRRig(t, domain.VisibilityPublic)
	env := envFor(r.srv.URL)
	env[client.EnvToken] = adminToken
	runCLI(t, env, "", "repo", "edit", "proj", "--issues", "owner").ok(t)
	dir := t.TempDir()
	a, _ := writePNG(t, dir, "a.png", 2, 2)
	b, _ := writePNG(t, dir, "b.png", 2, 2)

	res := runCLI(t, env, "", "issue", "comment", "proj", "99", "-m", "see", "--attach", a, "--attach", b)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "not found")
	links := reusedLinks(res.stderr)
	require.Len(t, links, 2, res.stderr)
	assert.Contains(t, links[0], "/a.png)")
	assert.Contains(t, links[1], "/b.png)")

	// Through the binary: the notice, the links, then the error line.
	stdout, stderr, code := runBinary(t, []string{client.EnvURL + "=" + r.srv.URL, client.EnvToken + "=" + adminToken},
		"mr", "comment", "proj", "99", "-m", "see", "--attach", a)
	assert.Empty(t, stdout)
	assert.Equal(t, 1, code)
	lines := strings.Split(strings.TrimRight(stderr, "\n"), "\n")
	require.Len(t, lines, 3, stderr)
	assert.Equal(t, "ermite: uploaded images, reuse them:", lines[0])
	assert.Regexp(t, attachmentLink, lines[1])
	assert.True(t, strings.HasPrefix(lines[2], "ermite: "), lines[2])
	assert.Contains(t, lines[2], "not found")
	assert.NotContains(t, stderr, adminToken)

	// `ermite attach` lists the images uploaded before a failure.
	text := filepath.Join(dir, "notes.txt")
	require.NoError(t, os.WriteFile(text, []byte("text"), 0o600))
	res = runCLI(t, env, "", "attach", "proj", a, text)
	require.Error(t, res.err)
	assert.Contains(t, res.err.Error(), "notes.txt")
	require.Len(t, reusedLinks(res.stderr), 1)
	assert.Empty(t, res.stdout)
}

func TestThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 999: "999", 1000: "1,000", 10120: "10,120", 1234567: "1,234,567", -8001: "-8,001"} {
		assert.Equal(t, want, thousands(n))
	}
}

// With --attach, a text that is not valid UTF-8 is refused before any call.
func TestAttachRefusesInvalidUTF8(t *testing.T) {
	f := versionFake(client.FeatureIssues, client.FeatureMergeRequests, client.FeatureAttachments)
	url := f.serve(t)
	img, _ := writePNG(t, t.TempDir(), "a.png", 1, 1)
	bad := "caf\xe9\n"
	for _, tc := range []struct {
		field string
		args  []string
	}{
		{"body", []string{"issue", "create", "proj", "--title", "T", "--body-file", "-"}},
		{"comment", []string{"issue", "comment", "proj", "2", "-m", "-"}},
		{"description", []string{"mr", "create", "proj", "--source", "feat", "--title", "T", "--description-file", "-"}},
		{"comment", []string{"mr", "comment", "proj", "1", "-m", "-"}},
	} {
		res := runCLI(t, envFor(url), bad, append(tc.args, "--attach", img)...)
		require.Error(t, res.err, tc.args)
		assert.Equal(t, "the "+tc.field+" is not valid UTF-8", res.err.Error(), tc.args)
		assert.Nil(t, reusedLinks(res.stderr))
	}
	calls, _ := f.snapshot()
	assert.Empty(t, calls, "nothing reaches the server")
}

// mr comment reports a missing message before it looks at the attachments.
func TestMRCommentMessageRequiredBeforeAttach(t *testing.T) {
	res := runCLI(t, envFor("http://127.0.0.1:1"), "", "mr", "comment", "proj", "1", "--attach", filepath.Join(t.TempDir(), "gone.png"))
	require.Error(t, res.err)
	assert.Equal(t, "--message is required unless --approve or --request-changes is set", res.err.Error())
}
