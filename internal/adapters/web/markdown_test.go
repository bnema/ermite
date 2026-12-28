// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"strings"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func renderMD(t *testing.T, src string) (string, []Heading) {
	t.Helper()
	h, outline, err := newMarkdown().render([]byte(src), "demo", "main", "docs")
	require.NoError(t, err)
	return string(h), outline
}

// AC4: raw HTML, javascript: links and SVG are neutralised.
func TestMarkdownNeutralisation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, src string
		absent    []string
		present   []string
	}{
		{
			"raw html block", "<script>alert(1)</script>\n\n<div onclick=\"x()\">hi</div>\n",
			[]string{"<script", "<div", "onclick", "alert(1)</"}, nil,
		},
		{
			"raw inline html", "a <img src=x onerror=alert(1)> b <b>c</b> <iframe src=//evil></iframe>\n",
			[]string{"<img", "onerror", "<iframe", "<b>"}, []string{"<p>a "},
		},
		{
			"javascript link", "[x](javascript:alert(1)) [y](JaVaScRiPt:alert(1)) [z](java\tscript:alert(1))\n",
			[]string{"javascript", "JaVaScRiPt", "href=\"java"}, []string{"<p>x y "},
		},
		{
			"data and other schemes", "[a](data:text/html,<script>1</script>) [b](vbscript:x) [c](file:///etc/passwd) [d](mailto:a@b.c) [e](//evil.example/x) [f](ftp://h/x)\n",
			[]string{"href=\"data", "vbscript", "file:", "mailto", "evil.example", "ftp:"}, []string{"<p>a b c d e f</p>"},
		},
		{
			"autolinks", "<javascript:alert(1)> <https://ok.example/a> <me@example.org>\n",
			[]string{"href=\"javascript", "mailto:"}, []string{`href="https://ok.example/a"`, "me@example.org"},
		},
		{
			"svg and images", "![logo](x.svg) ![remote](https://evil.example/p.png) ![](data:image/svg+xml;base64,PHN2Zz4=)\n\n<svg onload=alert(1)><circle/></svg>\n",
			[]string{"<img", "<svg", "onload", "evil.example", "base64", "src="}, []string{`<span class="alt">[logo]</span>`, `<span class="alt">[remote]</span>`, `<span class="alt">[image]</span>`},
		},
		{
			"escaped text", "# <b>x</b> & \"q\"\n\nplain <u>tags</u> & \"quotes\"\n",
			[]string{"<b>", "<u>"}, []string{"&amp;", "&quot;"},
		},
		{
			"title injection", "[x](https://a.example \"t\\\" onmouseover=\\\"alert(1)\")\n",
			[]string{"onmouseover=\"", " title="}, []string{`href="https://a.example"`},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, _ := renderMD(t, tt.src)
			for _, s := range tt.absent {
				assert.NotContains(t, out, s)
			}
			for _, s := range tt.present {
				assert.Contains(t, out, s)
			}
			// Whatever the input: no inline script, no event handler, no
			// style, no element that loads something.
			for _, banned := range []string{"<script", "<style", "<svg", "<img", "<iframe", "<object", "<embed", "<form", " on", "style="} {
				if banned == " on" {
					assert.NotRegexp(t, ` on[a-z]+=`, out)
					continue
				}
				assert.NotContains(t, strings.ToLower(out), banned)
			}
		})
	}
}

func TestMarkdownLinks(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, src, href string }{
		{"relative from the file's directory", "[a](other.md)", `href="/demo/blob/main/docs/other.md"`},
		{"parent", "[a](../LICENSE)", `href="/demo/blob/main/LICENSE"`},
		{"cannot climb out of the repository", "[a](../../../../etc/passwd)", `href="/demo/blob/main/etc/passwd"`},
		{"root relative", "[a](/src/main.go)", `href="/demo/blob/main/src/main.go"`},
		{"fragment on a file", "[a](x.md#part)", `href="/demo/blob/main/docs/x.md#part"`},
		{"dot is the repository", "[a](../)", `href="/demo"`},
		{"escaped segments", "[a](a%20b/c%3Fd.md)", `href="/demo/blob/main/docs/a%20b/c%3Fd.md"`},
		{"https is external", "[a](https://example.org/p?q=1)", `href="https://example.org/p?q=1" rel="nofollow noopener noreferrer"`},
		{"http too", "[a](http://example.org/)", `rel="nofollow noopener noreferrer"`},
		{"heading anchor", "[a](#Install Now)", ``},
		{"heading anchor ok", "[a](#install)", `href="#md-install"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out, _ := renderMD(t, tt.src)
			if tt.href == "" {
				assert.NotContains(t, out, "<a ")
				return
			}
			assert.Contains(t, out, tt.href)
		})
	}
}

func TestMarkdownOutline(t *testing.T) {
	t.Parallel()
	out, outline := renderMD(t, "# Title\n\n## Install `now`\n\n### Install `now`\n\ntext\n\n#### raw *em*\n\n##### Tom &amp; \\<b\\> `&lt;`\n")
	assert.Equal(t, []Heading{
		{Level: 1, ID: "md-title", Text: "Title"},
		{Level: 2, ID: "md-install-now", Text: "Install now"},
		{Level: 3, ID: "md-install-now-1", Text: "Install now"},
		{Level: 4, ID: "md-raw-em", Text: "raw em"},
		{Level: 5, ID: outline[len(outline)-1].ID, Text: "Tom & <b> &lt;"},
	}, outline, "ids are prefixed and unique, text has no markup")
	for _, h := range outline {
		assert.Contains(t, out, `id="`+h.ID+`"`)
	}
	// A heading cannot take the id of a page element.
	out, outline = renderMD(t, "# main\n\n# keys\n")
	assert.Equal(t, "md-main", outline[0].ID)
	assert.NotContains(t, out, `id="main"`)
	assert.NotContains(t, out, `id="keys"`)
}

func TestMarkdownGFM(t *testing.T) {
	t.Parallel()
	out, _ := renderMD(t, "| a | b |\n|:-|-:|\n| 1 | 2 |\n\n~~gone~~\n\n- [x] task\n")
	assert.Contains(t, out, `<th align="right">b</th>`, "alignment is an attribute, never a style")
	assert.NotContains(t, out, "style=")
	assert.Contains(t, out, "<del>gone</del>")
	assert.Contains(t, out, `type="checkbox"`)
}

func renderUntrustedMD(t *testing.T, src string) string {
	t.Helper()
	h, err := newMarkdown().renderUntrusted([]byte(src), "issue-desc-", nil)
	require.NoError(t, err)
	return string(h)
}

// An issue from the public form is rendered with the strictest policy.
func TestMarkdownUntrusted(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, src string
		absent    []string
		present   []string
	}{
		{"script", "<script>alert(1)</script>\n", []string{"<script", "alert(1)</"}, nil},
		{"img onerror", "a <img src=x onerror=alert(1)> b\n", []string{"<img", "onerror"}, []string{"<p>a "}},
		{"javascript link", "[x](javascript:alert(1))\n", []string{"javascript", "href"}, []string{"<p>x</p>"}},
		{"data link", "[x](data:text/html,<script>alert(1)</script>)\n", []string{"data:", "href", "<script"}, nil},
		{"vbscript and file", "[a](vbscript:x) [b](file:///etc/passwd)\n", []string{"vbscript", "file:", "href"}, []string{"a b"}},
		{"relative links lose the link", "[a](../../etc) [b](/proj/blob/main/x) [c](#frag)\n", []string{"href"}, []string{"a b c"}},
		{"protocol relative", "[x](//evil.test/p)\n", []string{"href", "evil"}, nil},
		{"https is kept with ugc", "[x](https://example.org/p?q=1)\n", nil,
			[]string{`href="https://example.org/p?q=1"`, `rel="nofollow noopener noreferrer ugc"`}},
		{"http is kept", "[x](http://example.org/)\n", nil, []string{`href="http://example.org/"`, "ugc"}},
		{"credentials are refused", "[x](https://user:pw@example.org/)\n", []string{"href", "pw"}, nil},
		{"mailto is kept", "[x](mailto:a@example.org)\n", nil, []string{`href="mailto:a@example.org"`, "ugc"}},
		{"mailto with query is refused", "[x](mailto:a@example.org?cc=b@example.org)\n", []string{"href"}, nil},
		{"autolink url", "<https://example.org/a> and <javascript:alert(1)>\n", []string{"href=\"javascript"}, []string{`rel="nofollow noopener noreferrer ugc"`}},
		{"autolink email", "<a@example.org>\n", nil, []string{`href="mailto:a@example.org"`, "ugc"}},
		{"bare url (GFM)", "see https://example.org/x now\n", nil, []string{`href="https://example.org/x"`, "ugc"}},
		{"image is its alt text", "![pwn](https://evil.test/p.png)\n", []string{"<img", "evil.test"}, []string{`<span class="alt">[pwn]</span>`}},
		{"reference link to javascript", "[x][r]\n\n[r]: javascript:alert(1)\n", []string{"javascript", "href"}, nil},
		{"entity-encoded scheme", "[x](&#106;avascript:alert(1))\n", []string{"avascript:", "href"}, nil},
		{"quote source is not a local note", "> ^2\n>\n> text\n", []string{"q-from", "#c2", "owner", " wrote"}, []string{"^2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			out := renderUntrustedMD(t, tt.src)
			for _, a := range tt.absent {
				assert.NotContains(t, out, a)
			}
			for _, p := range tt.present {
				assert.Contains(t, out, p)
			}
		})
	}
}

func TestMarkdownUntrustedBigInputs(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 10000)
	out := renderUntrustedMD(t, long)
	assert.Contains(t, out, long)

	rows := "| a | b |\n|---|---|\n" + strings.Repeat("| <b>x</b> | [l](javascript:1) |\n", 500)
	out = renderUntrustedMD(t, rows)
	assert.NotContains(t, out, "<b>")
	assert.NotContains(t, out, "javascript")
	assert.NotContains(t, out, "style=")

	deep := strings.Repeat("> ", 200) + "[x](javascript:1)\n"
	assert.NotContains(t, renderUntrustedMD(t, deep), "javascript")

	assert.NotContains(t, renderUntrustedMD(t, "[x](https://a.test/\"onmouseover=\"alert(1))\n"), "onmouseover=\"")
}

func TestNoteMarkdown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		source string
		links  int
	}{
		{"^2 ^99 a^2 _^2 ^^2 1^2", 1},
		{"`^2` [^2](https://example.org) [^2](javascript:alert(1))", 0},
		{"```\n^2\n```", 0},
		{"^2, ^2\n^2", 3},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			t.Parallel()
			h, err := newMarkdown().renderNote([]byte(tt.source), "demo", "main", "c1-", refResolver{note: func(n int64) (string, bool) { return "author", n == 2 }})
			require.NoError(t, err)
			assert.Equal(t, tt.links, strings.Count(string(h), `href="#c2"`), string(h))
			assert.NotContains(t, string(h), `href="#c99"`)
			assert.NotContains(t, string(h), "javascript:")
		})
	}
	h, err := newMarkdown().renderNote([]byte("# Heading\n\n<script>alert(1)</script>\n\n**bold** ^2"), "demo", "main", "c1-", refResolver{note: func(n int64) (string, bool) { return "author", n == 2 }})
	require.NoError(t, err)
	assert.Contains(t, string(h), `id="c1-heading"`)
	assert.Contains(t, string(h), "<strong>bold</strong>")
	assert.NotContains(t, string(h), "<script")
	assert.Contains(t, string(h), `title="note 2"`)
}

// A quote whose first paragraph is only ^N starts with a link to that note.
func TestQuoteSource(t *testing.T) {
	t.Parallel()
	t.Run("author entities and escapes stay literal", func(t *testing.T) {
		t.Parallel()
		res := refResolver{note: func(int64) (string, bool) { return `a&amp;b\*c<d>`, true }}
		h, err := newMarkdown().renderNote([]byte("> ^2\n>\n> text"), "demo", "main", "c1-", res)
		require.NoError(t, err)
		assert.Contains(t, string(h), `<a href="#c2" title="note 2" class="ref q-from">a&amp;amp;b\*c&lt;d&gt; wrote</a>`)
	})
	res := refResolver{note: func(n int64) (string, bool) { return "<alice>", n == 2 }}
	const source = `<a href="#c2" title="note 2" class="ref q-from">&lt;alice&gt; wrote</a>`
	tests := []struct {
		name, md string
		sources  int
	}{
		{"first paragraph", "> ^2\n>\n> text\n\nhello", 1},
		{"nested quotes", "> ^2\n>\n> > ^2\n> >\n> > deep\n>\n> text", 2},
		{"missing note", "> ^99\n>\n> text", 0},
		{"with other text", "> ^2 text", 0},
		{"same paragraph as the text", "> ^2\n> text", 0},
		{"not first", "> text\n>\n> ^2", 0},
		{"outside a quote", "^2\n\ntext", 0},
		{"code", "> `^2`\n>\n> text", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			h, err := newMarkdown().renderNote([]byte(tt.md), "demo", "main", "c1-", res)
			require.NoError(t, err)
			assert.Equal(t, tt.sources, strings.Count(string(h), source), string(h))
			assert.Equal(t, tt.sources, strings.Count(string(h), "q-from"), string(h))
		})
	}
}

func TestNumberReferences(t *testing.T) {
	t.Parallel()
	numbers := func(n int64) (string, domain.NumberKind, bool) {
		switch n {
		case 3:
			return "/demo/issues/3", domain.NumberIssue, true
		case 4:
			return "/demo/merge-requests/4", domain.NumberMergeRequest, true
		}
		return "", domain.NumberNone, false
	}
	tests := []struct {
		source string
		want   []string
		not    []string
	}{
		{"fix #3 and #4, not #9", []string{`<a href="/demo/issues/3" title="issue 3" class="ref">#3</a>`, `title="merge request 4"`}, []string{"/issues/9", "#9</a>"}},
		{"abc#3 _#3 ##3 1#3", nil, []string{"<a "}},
		{"&#39; &#3;", nil, []string{"<a "}},
		{"`#3`\n\n```\n#3\n```", nil, []string{"<a "}},
		{"[#3](https://example.org)", []string{`href="https://example.org"`}, []string{"/demo/issues/3"}},
		{"#3\n#3", []string{`href="/demo/issues/3"`}, nil},
		{"#03 #12345678901", nil, []string{"<a "}},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			t.Parallel()
			h, err := newMarkdown().renderIssue([]byte(tt.source), "demo", "main", "i-", numbers)
			require.NoError(t, err)
			for _, w := range tt.want {
				assert.Contains(t, string(h), w)
			}
			for _, w := range tt.not {
				assert.NotContains(t, string(h), w)
			}
			u, err := newMarkdown().renderUntrusted([]byte(tt.source), "i-", numbers)
			require.NoError(t, err)
			assert.Equal(t, strings.Count(string(h), `class="ref"`), strings.Count(string(u), `class="ref"`))
		})
	}
	// Without a resolver nothing links.
	h, err := newMarkdown().renderUntrusted([]byte("#3"), "i-", nil)
	require.NoError(t, err)
	assert.NotContains(t, string(h), "<a ")
}

func TestNumberAndNoteReferencesTogether(t *testing.T) {
	t.Parallel()
	h, err := newMarkdown().renderNote([]byte("see ^2 and #3."), "demo", "main", "c1-", refResolver{
		note:    func(n int64) (string, bool) { return "author", n == 2 },
		numbers: func(n int64) (string, domain.NumberKind, bool) { return "/demo/issues/3", domain.NumberIssue, n == 3 },
	})
	require.NoError(t, err)
	assert.Contains(t, string(h), `href="#c2"`)
	assert.Contains(t, string(h), `href="/demo/issues/3"`)
	assert.Contains(t, string(h), "and ")
}

func TestNumberResolverCapsLookups(t *testing.T) {
	t.Parallel()
	nums := mocks.NewIssueNumberResolver(t)
	nums.EXPECT().Kind(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(domain.NumberIssue, nil).Times(maxNumberLookups)
	srv := &Server{cfg: Config{IssueNumbers: nums}}
	resolve := srv.numberResolver(t.Context(), "demo")
	require.NotNil(t, resolve)
	for n := int64(1); n <= maxNumberLookups+10; n++ {
		_, _, ok := resolve(n)
		assert.Equal(t, n <= maxNumberLookups, ok, n)
	}
	_, _, ok := resolve(1) // memoized
	assert.True(t, ok)
}

func TestNumberReferenceTitleFromKindNotHref(t *testing.T) {
	t.Parallel()
	numbers := func(n int64) (string, domain.NumberKind, bool) {
		return "/owner/merge-requests/issues/3", domain.NumberIssue, true
	}
	h, err := newMarkdown().renderIssue([]byte("see #3"), "merge-requests", "main", "i-", numbers)
	require.NoError(t, err)
	assert.Contains(t, string(h), `title="issue 3"`)
	assert.NotContains(t, string(h), "merge request 3")
}

func TestMarkdownFencedHighlight(t *testing.T) {
	tests := []struct {
		name, info, code string
		highlighted      bool
	}{
		{"go", "go", "package main\nfunc main() {}\n", true},
		{"info suffix", "go example", "package main\n", true},
		{"unknown", "not-a-real-language", "<script>\n", false},
		{"empty", "", "<script>\n", false},
		{"html", "html", "<script>alert(1)</script>\n", true},
		{"injection", `go" onmouseover=x`, "package main\n", false},
		{"oversize", "go", strings.Repeat("x", markdownBlockBytes+1) + "\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src := "```" + tt.info + "\n" + tt.code + "```\n"
			for _, untrusted := range []bool{false, true} {
				var h string
				if untrusted {
					out, err := newMarkdown().renderUntrusted([]byte(src), "test-", nil)
					require.NoError(t, err)
					h = string(out)
				} else {
					h, _ = renderMD(t, src)
				}
				assert.Equal(t, tt.highlighted, strings.Contains(h, `<pre class="chroma">`))
				assert.NotContains(t, h, "<script>")
				assert.NotContains(t, h, `style=`)
				assert.NotContains(t, h, `onmouseover`)
				if tt.name == "go" {
					assert.Contains(t, h, `<span class="kn">package</span>`)
				}
				if tt.name == "html" {
					assert.Contains(t, h, "&lt;")
					assert.Contains(t, h, "script")
				}
				if !tt.highlighted {
					assert.NotContains(t, h, "<span")
					assert.Contains(t, h, "<pre><code")
				}
			}
		})
	}
}

func TestMarkdownHighlightMarkers(t *testing.T) {
	h, _ := renderMD(t, "```go\n// invisible \u202e\n```\n")
	assert.Contains(t, h, `class="ctl"`)
	assert.Contains(t, h, "U+202E")
	assert.NotContains(t, h, "\u202e")
}

func TestMarkdownHighlightDocumentBudget(t *testing.T) {
	// Even thousands of tiny blocks may only attempt 128 lexes per document.
	h, _ := renderMD(t, strings.Repeat("```go\npackage main\n```\n\n", 1000))
	assert.LessOrEqual(t, strings.Count(h, `<pre class="chroma">`), 128)
	assert.Contains(t, h, "<pre><code")
	// The byte budget also stops blocks before the block-count budget.
	block := "```go\n//" + strings.Repeat("x", markdownBlockBytes-4) + "\n```\n\n"
	h, _ = renderMD(t, strings.Repeat(block, 6))
	assert.LessOrEqual(t, strings.Count(h, `<pre class="chroma">`), 4)
	assert.Contains(t, h, "<pre><code")
}

func TestMarkdownVideos(t *testing.T) {
	for _, tc := range []struct {
		name, source, want string
		video              bool
	}{
		{"relative", `![demo](clips/demo.mp4)`, `src="/demo/raw/main/docs/clips/demo.mp4" aria-label="demo"`, true},
		{"root mov", `![demo](/clip.MOV)`, `src="/demo/raw/main/clip.MOV"`, true},
		{"webm", `![demo](clip.webm)`, `src="/demo/raw/main/docs/clip.webm"`, true},
		{"m4v", `![demo](clip.m4v)`, `src="/demo/raw/main/docs/clip.m4v"`, true},
		{"ogv", `![demo](clip.ogv)`, `src="/demo/raw/main/docs/clip.ogv"`, true},
		{"external image", `![demo](https://github.com/demo.mp4)`, `src="https://github.com/demo.mp4"`, true},
		{"autolink", `https://github.com/user-attachments/assets/uuid`, `src="https://github.com/user-attachments/assets/uuid"`, true},
		{"angle autolink", `<https://github.com/user-attachments/assets/uuid>`, `src="https://github.com/user-attachments/assets/uuid"`, true},
		{"standalone link", `[clip](https://github.com/user-attachments/assets/uuid)`, `aria-label="clip"`, true},
		{"repo link", `[Source](https://github.com/org/project)`, `<a href="https://github.com/org/project"`, false},
		{"issue link", `[Issue](https://github.com/org/project/issues/123)`, `<a href="https://github.com/org/project/issues/123"`, false},
		{"root autolink", `https://github.com`, `<a href="https://github.com"`, false},
		{"root link", `[GitHub](https://github.com/)`, `<a href="https://github.com/"`, false},
		{"standalone video extension", `[clip](https://user-images.githubusercontent.com/demo.MP4?download=1)`, `<video controls`, true},
		{"video autolink", `https://github.com/demo.webm`, `<video controls`, true},
		{"attachment missing id", `https://github.com/user-attachments/assets/`, `<a href=`, false},
		{"attachment extra segment", `https://github.com/user-attachments/assets/id/extra`, `<a href=`, false},
		{"attachment nonvideo extension", `https://github.com/user-attachments/assets/id.png`, `<a href=`, false},
		{"attachment other host", `https://user-images.githubusercontent.com/user-attachments/assets/id`, `<a href=`, false},
		{"inline link", `see [clip](https://github.com/user-attachments/assets/uuid) here`, `<a href=`, false},
		{"blocked image", `![demo](https://evil.example/demo.mp4)`, `<span class="alt">[demo]</span>`, false},
		{"blocked link", `https://evil.example/demo.mp4`, `<a href=`, false},
		{"host suffix", `![demo](https://github.com.evil.example/demo.mp4)`, `<span class="alt">`, false},
		{"credentials", `![demo](https://evil@github.com/demo.mp4)`, `<span class="alt">`, false},
		{"protocol relative", `![demo](//github.com/demo.mp4)`, `<span class="alt">`, false},
		{"javascript", `![demo](javascript:demo.mp4)`, `<span class="alt">`, false},
		{"ordinary image", `![demo](demo.png)`, `<img class="repo-img" src="/demo/raw/main/docs/demo.png" alt="demo">`, false},
		{"escaped alt", `![a " & \<b\>](clip.mp4)`, `aria-label="a &quot; &amp; &lt;b&gt;"`, true},
		{"escaped path", `![demo](<a"&b.mp4>)`, `src="/demo/raw/main/docs/a%22&amp;b.mp4"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := renderMD(t, tc.source)
			assert.Contains(t, h, tc.want)
			assert.Equal(t, tc.video, strings.Contains(h, `<video controls preload="metadata"`))
			untrusted, err := newMarkdown().renderUntrusted([]byte(tc.source), "u-", nil)
			require.NoError(t, err)
			assert.NotContains(t, string(untrusted), "<video")
		})
	}
	t.Run("configured host", func(t *testing.T) {
		m := newMarkdown("clips.example")
		h, _, err := m.render([]byte(`![demo](https://clips.example/a.mp4)`), "demo", "main", "")
		require.NoError(t, err)
		assert.Contains(t, string(h), "<video")
		h, _, err = m.render([]byte(`![demo](https://github.com/a.mp4)`), "demo", "main", "")
		require.NoError(t, err)
		assert.NotContains(t, string(h), "<video")
	})
}

func TestMarkdownRepositoryImages(t *testing.T) {
	t.Parallel()
	const alt = `<span class="alt">[x]</span>`
	for _, tc := range []struct{ name, source, want string }{
		{"relative", `![x](img/a.png)`, `<img class="repo-img" src="/demo/raw/main/docs/img/a.png" alt="x">`},
		{"root", `![x](/a.JPG)`, `src="/demo/raw/main/a.JPG"`},
		{"jpeg", `![x](a.jpeg)`, `src="/demo/raw/main/docs/a.jpeg"`},
		{"gif", `![x](a.gif)`, `src="/demo/raw/main/docs/a.gif"`},
		{"webp", `![x](a.webp)`, `src="/demo/raw/main/docs/a.webp"`},
		{"query", `![x](a.png?raw=true)`, `src="/demo/raw/main/docs/a.png"`},
		{"above the root", `![x](../../../other/a.png)`, `src="/demo/raw/main/other/a.png"`},
		{"in a link", `[![x](a.png)](https://example.com)`, `rel="nofollow noopener noreferrer"><img class="repo-img"`},
		{"escaped", `![a "b"](<a"&b.png>)`, `src="/demo/raw/main/docs/a%22&amp;b.png" alt="a &quot;b&quot;"`},
		{"svg", `![x](a.svg)`, alt},
		{"no extension", `![x](a)`, alt},
		{"remote", `![x](https://evil.example/a.png)`, alt},
		{"protocol relative", `![x](//evil.example/a.png)`, alt},
		{"scheme", `![x](javascript:a.png)`, alt},
		{"data", `![x](data:image/png;base64,AAAA.png)`, alt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := renderMD(t, tc.source)
			assert.Contains(t, h, tc.want)
			assert.Equal(t, tc.want != alt, strings.Contains(h, "<img"))
		})
	}

	// Discussions, release notes and anonymous text keep the alt text.
	src := []byte(`![x](a.png)`)
	note, err := newMarkdown().renderNote(src, "demo", "main", "c1-", refResolver{})
	require.NoError(t, err)
	assert.Equal(t, "<p>"+alt+"</p>\n", string(note))
	discussion, err := newMarkdown().renderDiscussion(src, "demo", "main", "c1-", refResolver{}, nil)
	require.NoError(t, err)
	assert.Equal(t, "<p>"+alt+"</p>\n", string(discussion))
	untrusted, err := newMarkdown().renderUntrusted(src, "u-", nil)
	require.NoError(t, err)
	assert.Equal(t, "<p>"+alt+"</p>\n", string(untrusted))
}

func TestMarkdownMediaCaption(t *testing.T) {
	t.Parallel()
	const hidden = `<span class="md-cap" aria-hidden="true">`
	for _, tc := range []struct{ name, source, want string }{
		{"descriptive alt", `![two split panes](a.png)`, hidden + `two split panes</span>`},
		{"title", `![x](a.png "The picker")`, `<span class="md-cap">The picker</span>`},
		{"escaped title", `![x](a.png "<b>")`, `<span class="md-cap">&lt;b&gt;</span>`},
		{"centred", `<p align="center"><img src="a.png" alt="two split panes" width="800"></p>`, hidden},
		{"video image", `![two split panes](a.mp4)`, `</video>` + hidden},
		{"video link", `[two split panes](https://github.com/demo.webm)`, `</video>` + hidden},
		{"title references", `![x](a.png "Tom &amp; Jerry")`, `<span class="md-cap">Tom &amp; Jerry</span>`},
		{"alt references", `![Tom &amp; \<b\> show](a.png)`, hidden + `Tom &amp; &lt;b&gt; show</span>`},
		{"alt code span", "![the `&amp;` entity here](a.png)", hidden + `the &amp;amp; entity here</span>`},
		{"label references", `[Tom &amp; Jerry show](https://github.com/demo.webm)`, hidden + `Tom &amp; Jerry show</span>`},
		{"decoded once", `![x](a.png "use \&lt; &#38;lt;")`, `<span class="md-cap">use &amp;lt; &amp;lt;</span>`},
		{"tight list", `- ![two split panes](a.png)`, hidden},
		{"video link in a tight list", `- [two split panes](https://github.com/demo.webm)`, ""},
		{"centred, no width", `<p align="center"><img src="a.png" alt="two split panes"></p>`, hidden},
		{"centred, 400 wide", `<p align="center"><img src="a.png" alt="two split panes" width="400"></p>`, hidden},
		{"centred, 399 wide", `<p align="center"><img src="a.png" alt="two split panes" width="399"></p>`, ""},
		{"name only", `![Demo preview](a.png)`, ""},
		{"file name", `![Screenshot from today.png](a.png)`, ""},
		{"video autolink", `https://github.com/demo.webm`, ""},
		{"in a text", `see ![two split panes](a.png)`, ""},
		{"linked", `[![two split panes](a.png)](https://example.com)`, ""},
		{"small logo", `<p align="center"><img src="a.png" alt="the project logo" width="96"></p>`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := renderMD(t, tc.source)
			if tc.want == "" {
				assert.NotContains(t, h, "md-cap")
				return
			}
			assert.Contains(t, h, tc.want)
		})
	}
}

// Anonymous text loads no media, so it shows no caption either.
func TestMarkdownUntrustedMediaCaption(t *testing.T) {
	t.Parallel()
	src := []byte("![two split panes](a.png \"A title\")\n\n![two split panes](a.mp4)\n\n" +
		"[two split panes](https://github.com/demo.webm)\n")
	h, err := newMarkdown().renderUntrusted(src, "u-", nil)
	require.NoError(t, err)
	for _, absent := range []string{"md-cap", "<img", "<video"} {
		assert.NotContains(t, string(h), absent)
	}
}

func TestMarkdownCenteredImage(t *testing.T) {
	t.Parallel()
	const img = `<img class="repo-img" src="/demo/raw/main/docs/a.png" alt="x" width="96">`
	const want = `<p align="center">` + img + "</p>\n"
	for _, tc := range []struct{ name, source, want string }{
		{"one line", `<p align="center"><img src="a.png" alt="x" width="96"></p>`, want},
		{"several lines", "<p align=\"center\">\n  <img src=\"a.png\" alt=\"x\" width=\"96\" />\n</p>", want},
		{"case", `<P ALIGN="Center"><IMG SRC="a.png" ALT="x" WIDTH="96"></P>`, want},
		{"no alt, no width", `<p align="center"><img src="/a.png"></p>`, `<p align="center"><img class="repo-img" src="/demo/raw/main/a.png" alt="image"></p>`},
		// As in a browser, the first of two attributes wins.
		{"duplicate", `<p align="center"><img src="a.png" src="https://evil.example/b.png"></p>`, `src="/demo/raw/main/docs/a.png" alt="image">`},
		{"in a quote", "> <p align=\"center\">\n> <img src=\"a.png\">\n> </p>", `<p align="center"><img class="repo-img"`},
		{"widest, in a list", `- <p align="center"><img src="a.png" width="9999"></p>`, `width="9999">`},
		{"two blocks", "<p align=\"center\"><img src=\"b.png\"></p>\n\n<p align=\"center\"><img src=\"a.png\" alt=\"x\" width=\"96\"></p>", want},
		{"escaped", `<p align="center"><img src="a.png" alt="&quot;&gt;<b>"></p>`, `alt="&quot;&gt;&lt;b&gt;">`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := renderMD(t, tc.source)
			assert.Contains(t, h, tc.want)
		})
	}

	for name, source := range map[string]string{
		"remote":            `<p align="center"><img src="https://evil.example/a.png"></p>`,
		"protocol relative": `<p align="center"><img src="//evil.example/a.png"></p>`,
		"data":              `<p align="center"><img src="data:image/png;base64,AAAA.png"></p>`,
		"svg":               `<p align="center"><img src="a.svg"></p>`,
		"no src":            `<p align="center"><img alt="x"></p>`,
		"event handler":     `<p align="center"><img src="a.png" onerror="alert(1)"></p>`,
		"style":             `<p align="center" style="x"><img src="a.png"></p>`,
		"other alignment":   `<p align="right"><img src="a.png"></p>`,
		"no alignment":      `<p><img src="a.png"></p>`,
		"other element":     `<div align="center"><img src="a.png"></div>`,
		"bad width":         `<p align="center"><img src="a.png" width="100%"></p>`,
		"two images":        `<p align="center"><img src="a.png"><img src="b.png"></p>`,
		"text":              `<p align="center">hi<img src="a.png"></p>`,
		"trailing":          `<p align="center"><img src="a.png"></p><script>alert(1)</script>`,
		"comment":           `<p align="center"><!-- c --><img src="a.png"></p>`,
		"unclosed":          `<p align="center"><img src="a.png">`,
		"unfinished tag":    `<p align="center"><img src="a.png"></p><script`,
		"unfinished image":  `<p align="center"><img src="a.png"></p><img src="b`,
		"end attribute":     `<p align="center"><img src="a.png"></p onclick="x">`,
		"zero width":        `<p align="center"><img src="a.png" width="0"></p>`,
		"huge width":        `<p align="center"><img src="a.png" width="10000"></p>`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, _ := renderMD(t, source)
			assert.Equal(t, "<!-- raw HTML omitted -->\n", h)
		})
	}

	// Only the files of a repository keep the form.
	src := []byte(`<p align="center"><img src="a.png"></p>`)
	note, err := newMarkdown().renderNote(src, "demo", "main", "c1-", refResolver{})
	require.NoError(t, err)
	assert.NotContains(t, string(note), "<img")
	discussion, err := newMarkdown().renderDiscussion(src, "demo", "main", "c1-", refResolver{}, nil)
	require.NoError(t, err)
	assert.NotContains(t, string(discussion), "<img")
	untrusted, err := newMarkdown().renderUntrusted(src, "u-", nil)
	require.NoError(t, err)
	assert.NotContains(t, string(untrusted), "<img")
}

func TestMarkdownCommitAndMRReferences(t *testing.T) {
	t.Parallel()
	full := "f25742a" + strings.Repeat("b", 33)
	for _, tt := range []struct {
		source         string
		links, lookups int
	}{
		{"f25742a", 1, 1}, {full, 1, 1}, {"abcdef0", 0, 1},
		{"`" + full + " !37`", 0, 0}, {"```\n" + full + " !37\n```", 0, 0},
		{"[" + full + " !37](https://example.com)", 0, 0},
		{"[" + full + "](javascript:bad)", 0, 0},
		{"word" + full, 0, 0}, {full + "word", 0, 0}, {full + "a", 0, 0},
		{"é" + full, 0, 0}, {"https://example.com/" + full, 0, 0}, {"path/" + full, 0, 0},
		{"(!37)", 1, 0}, {"!38", 0, 0}, {"!39", 0, 0}, {"word!37", 0, 0},
		{"f25742a !37 #37", 3, 1},
	} {
		t.Run(tt.source, func(t *testing.T) {
			t.Parallel()
			calls := 0
			res := refResolver{mergeRequests: true, commits: func(sha string) (string, string, bool) {
				calls++
				return "/demo/commit/" + full, full[:7], strings.HasPrefix(sha, "f25742a")
			}, numbers: func(n int64) (string, domain.NumberKind, bool) {
				if n == 39 {
					return "/demo/issues/39", domain.NumberIssue, true
				}
				return "/demo/merge-requests/37", domain.NumberMergeRequest, n == 37
			}}
			h, err := newMarkdown().renderNote([]byte(tt.source), "demo", "main", "r-", res)
			require.NoError(t, err)
			assert.Equal(t, tt.links, strings.Count(string(h), `class="ref"`), string(h))
			assert.Equal(t, tt.lookups, calls)
			if tt.source == full {
				assert.Contains(t, string(h), `href="/demo/commit/`+full+`" class="ref">f25742a</a>`)
			}
		})
	}
}

func TestMarkdownUntrustedNoNewReferences(t *testing.T) {
	t.Parallel()
	h, err := newMarkdown().renderUntrusted([]byte("f25742a !37"), "u-", func(int64) (string, domain.NumberKind, bool) {
		t.Fatal("untrusted !N must not look up a number")
		return "", domain.NumberNone, false
	})
	require.NoError(t, err)
	assert.Equal(t, "<p>f25742a !37</p>\n", string(h))
}

func TestMarkdownAlerts(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"note", "tip", "important", "warning", "caution"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			out, _ := renderMD(t, "> [!"+strings.ToUpper(kind)+"]\n> Be **careful**.\n> Second line.\n")
			assert.Contains(t, out, `<div class="md-alert md-alert-`+kind+`" role="note">`)
			assert.Contains(t, out, `<span class="ico i-alert-`+kind+`" aria-hidden="true"></span>`)
			assert.Contains(t, out, "<p>Be <strong>careful</strong>.\nSecond line.</p>")
			assert.NotContains(t, out, "[!")
			assert.NotContains(t, out, "<blockquote>")
		})
	}

	t.Run("lowercase marker and blocks after it", func(t *testing.T) {
		t.Parallel()
		out, _ := renderMD(t, "> [!warning]\n>\n> - one\n> - two\n")
		assert.Contains(t, out, `md-alert-warning`)
		assert.Contains(t, out, "<li>one</li>")
	})

	t.Run("marker with trailing spaces", func(t *testing.T) {
		t.Parallel()
		out, _ := renderMD(t, "> [!TIP]  \n> text\n")
		assert.Contains(t, out, `md-alert-tip`)
		assert.Contains(t, out, "<p>text</p>")
	})

	t.Run("marker then a block", func(t *testing.T) {
		t.Parallel()
		out, _ := renderMD(t, "> [!NOTE]\n>\n> text\n")
		assert.Contains(t, out, `md-alert-note`)
		assert.NotContains(t, out, "<p></p>")
		assert.Contains(t, out, "<p>text</p>")
	})

	for name, src := range map[string]string{
		"unknown kind":        "> [!DANGER]\n> text\n",
		"text on marker line": "> [!NOTE] text\n",
		"not first line":      "> text\n> [!NOTE]\n",
		"nested in a list":    "- > [!NOTE]\n  > text\n",
		"not a quote":         "[!NOTE]\ntext\n",
		"marker alone":        "> [!NOTE]\n",
		"marker and blank":    "> [!NOTE]\n>\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			out, _ := renderMD(t, src)
			assert.NotContains(t, out, "md-alert")
			assert.Contains(t, out, "[!")
		})
	}
}
