// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bufio"
	"bytes"
	"html"
	"html/template"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/mediapolicy"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer"
	gmhtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// headingIDPrefix keeps the ids of README headings apart from the ids of the
// page (main, keys, cmd-list…): a heading must not be able to take one.
const headingIDPrefix = "md-"

// markdown renders the Markdown of a repository. Its output is safe to put in
// a page: raw HTML is dropped, and links and images follow the policy below.
// The centred image of centeredImage is read, never copied.
//
// Link policy:
//   - http and https links are kept, with rel="nofollow noopener noreferrer";
//   - relative links and links to the root of the repository are rewritten to
//     the blob route of the ref being viewed, never above the repository root;
//   - #fragments point at the (prefixed) heading ids;
//   - everything else (javascript:, data:, vbscript:, file:, mailto:,
//     protocol-relative //host, empty targets…) loses its link: the text stays;
//   - video images (.mp4, .webm, .mov, .m4v, .ogv) become native players
//     from the raw route or an allowlisted HTTP(S) host;
//   - in the files of a repository, its PNG, JPEG, GIF and WebP images load
//     from the raw route; every other image shows its alt text;
//   - standalone links and autolinks to allowlisted hosts become players only
//     for video extensions or GitHub /user-attachments/assets/<id> paths.
type markdown struct {
	md         goldmark.Markdown
	videoHosts []string
}

func newMarkdown(hosts ...string) *markdown {
	return &markdown{videoHosts: mediapolicy.Hosts(hosts), md: goldmark.New(
		goldmark.WithExtensions(extension.GFM),
		goldmark.WithParserOptions(parser.WithAutoHeadingID()),
		goldmark.WithRendererOptions(
			renderer.WithNodeRenderers(util.Prioritized(altRenderer{}, 100), util.Prioritized(fencedRenderer{}, 100), util.Prioritized(alertRenderer{}, 100)),
			// No html.WithUnsafe(): raw HTML blocks and inline tags are dropped.
			// Table alignment as an align attribute: the CSP forbids style="".
			extension.WithTableCellAlignMethod(extension.TableCellAlignAttribute),
		),
	)}
}

// render turns source into HTML and the outline of its headings. repo and ref
// are where relative links point; dir is the directory of the Markdown file
// in the repository, "" for the root.
func (m *markdown) render(source []byte, repo, ref, dir string) (template.HTML, []Heading, error) {
	return m.renderWithIDs(source, repo, ref, dir, headingIDPrefix)
}

// renderWithIDs is render with the prefix of the heading ids and of the
// #fragment links chosen, so that several documents on one page (the summaries
// of a run) do not share ids.
func (m *markdown) renderWithIDs(source []byte, repo, ref, dir, idPrefix string) (template.HTML, []Heading, error) {
	return m.renderPolicy(source, linkPolicy{repo: repo, ref: ref, dir: dir, idPrefix: idPrefix, repoImages: true}, refResolver{})
}

// renderNote uses the repository Markdown policy, then adds local note links
// and links to issues and merge requests.
func (m *markdown) renderNote(source []byte, repo, ref, idPrefix string, refs refResolver) (template.HTML, error) {
	h, _, err := m.renderPolicy(source, linkPolicy{repo: repo, ref: ref, idPrefix: idPrefix}, refs)
	return h, err
}

func (m *markdown) renderDiscussion(source []byte, repo, ref, idPrefix string, refs refResolver, attachment func(string) string) (template.HTML, error) {
	h, _, err := m.renderPolicy(source, linkPolicy{repo: repo, ref: ref, idPrefix: idPrefix, attachment: attachment}, refs)
	return h, err
}

// renderIssue renders the trusted body of an issue: the policy of render, plus
// links to issues and merge requests.
func (m *markdown) renderIssue(source []byte, repo, ref, idPrefix string, numbers func(int64) (string, domain.NumberKind, bool)) (template.HTML, error) {
	h, _, err := m.renderPolicy(source, linkPolicy{repo: repo, ref: ref, idPrefix: idPrefix}, refResolver{numbers: numbers, mergeRequests: true})
	return h, err
}

// refResolver tells which references of a text are links.
type refResolver struct {
	// note tells whether ^N names a note of the page and returns its shown
	// author, for the source line of a quote (nil: no ^N links).
	note func(int64) (author string, ok bool)
	// commits resolves a hex prefix to a server-built commit href.
	commits       func(string) (href, label string, ok bool)
	mergeRequests bool
	// numbers gives the page of the issue or merge request #N, when it exists
	// (nil: no #N links). The href is built by the server, never from the text.
	numbers func(int64) (href string, kind domain.NumberKind, ok bool)
}

// renderUntrusted renders Markdown written by an anonymous visitor (an issue
// approved from the public form). On top of the policy of render, which already
// drops raw HTML, this renderer never loads an image or video:
//   - only http, https and mailto links are kept, every one with
//     rel="nofollow noopener noreferrer ugc"; relative links, #fragments and
//     every other scheme lose their link and keep the text;
//   - nothing points into the repository.
func (m *markdown) renderUntrusted(source []byte, idPrefix string, numbers func(int64) (string, domain.NumberKind, bool)) (template.HTML, error) {
	h, _, err := m.renderPolicy(source, linkPolicy{idPrefix: idPrefix, untrusted: true}, refResolver{numbers: numbers})
	return h, err
}

func (m *markdown) renderPolicy(source []byte, pol linkPolicy, res refResolver) (template.HTML, []Heading, error) {
	pc := parser.NewContext(parser.WithIDs(&prefixedIDs{prefix: pol.idPrefix, inner: parser.NewContext().IDs()}))
	doc := m.md.Parser().Parse(text.NewReader(source), parser.WithContext(pc))
	alerts(doc, source)
	pol.source = source
	pol.videoHosts = m.videoHosts
	// Collect eligible text before the policy unwraps rejected links: their
	// labels must not accidentally become references either.
	var refs []*ast.Text
	if pol.untrusted {
		res.commits = nil
		res.mergeRequests = false
	}
	if res.note != nil || res.numbers != nil || res.commits != nil {
		_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
			if !entering {
				return ast.WalkContinue, nil
			}
			switch n := n.(type) {
			case *ast.CodeSpan, *ast.Link, *ast.AutoLink, *ast.Image, *ast.CodeBlock, *ast.FencedCodeBlock:
				return ast.WalkSkipChildren, nil
			case *ast.Text:
				refs = append(refs, n)
			}
			return ast.WalkContinue, nil
		})
	}
	pol.apply(doc)
	quoteSources(doc, source, res)
	for _, t := range refs {
		references(t, source, res)
	}

	doc.SetAttributeString(markdownBudgetKey, &markdownLexBudget{deadline: time.Now().Add(markdownLexTime)})
	var buf bytes.Buffer
	if err := m.md.Renderer().Render(&buf, source, doc); err != nil {
		return "", nil, err
	}
	// #nosec G203 -- goldmark without WithUnsafe escapes text and drops raw
	// HTML; linkPolicy has removed every URL it does not allow.
	return template.HTML(buf.String()), outline(doc, source), nil
}

// prefixedIDs prefixes the heading ids that goldmark generates.
type prefixedIDs struct {
	prefix string
	inner  parser.IDs
}

func (p *prefixedIDs) Generate(value []byte, kind ast.NodeKind) []byte {
	return append([]byte(p.prefix), p.inner.Generate(value, kind)...)
}

func (p *prefixedIDs) Put(value []byte) { p.inner.Put(value) }

// outline lists the headings of a document in order.
func outline(doc ast.Node, source []byte) []Heading {
	var out []Heading
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		h, ok := n.(*ast.Heading)
		if !ok || !entering {
			return ast.WalkContinue, nil
		}
		id, _ := h.AttributeString("id")
		idb, _ := id.([]byte)
		out = append(out, Heading{Level: h.Level, ID: string(idb), Text: plainText(h, source)})
		return ast.WalkSkipChildren, nil
	})
	return out
}

// decodeText resolves the escapes and references of Markdown source, in one
// pass: a decoded text is never decoded again.
func decodeText(source []byte) string {
	var b bytes.Buffer
	w := bufio.NewWriter(&b)
	// The writer of the renderer escapes for HTML what it decodes.
	gmhtml.DefaultWriter.Write(w, source)
	_ = w.Flush() // a bytes.Buffer does not fail
	return html.UnescapeString(b.String())
}

// plainText is the text of a node without markup.
func plainText(n ast.Node, source []byte) string {
	var b strings.Builder
	_ = ast.Walk(n, func(c ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch t := c.(type) {
		case *ast.Text:
			// A code span keeps its source as written.
			if t.IsRaw() {
				b.Write(t.Value(source))
			} else {
				b.WriteString(decodeText(t.Value(source)))
			}
			if t.SoftLineBreak() || t.HardLineBreak() {
				b.WriteByte(' ')
			}
		case *ast.String:
			b.Write(t.Value)
		}
		return ast.WalkContinue, nil
	})
	return strings.TrimSpace(b.String())
}

// linkPolicy applies the link and image policy to a parsed document.
type linkPolicy struct {
	repo, ref, dir string
	source         []byte
	// idPrefix is the prefix of the heading ids that #fragment links point at.
	idPrefix string
	// untrusted is the policy of text from an anonymous visitor.
	untrusted  bool
	videoHosts []string
	// raw points repository paths at the raw route instead of the blob page.
	raw bool
	// repoImages loads the raster images of the repository.
	repoImages bool
	attachment func(string) string
}

const (
	relExternal  = "nofollow noopener noreferrer"
	relUntrusted = "nofollow noopener noreferrer ugc"
)

func (p linkPolicy) rel() []byte {
	if p.untrusted {
		return []byte(relUntrusted)
	}
	return []byte(relExternal)
}

func (p linkPolicy) apply(doc ast.Node) {
	// Collect first, change after: the walk must not see the tree move.
	var links, images, autos []ast.Node
	var blocks []*ast.HTMLBlock
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.HTMLBlock:
			blocks = append(blocks, n)
		case *ast.Link:
			links = append(links, n)
		case *ast.Image:
			images = append(images, n)
		case *ast.AutoLink:
			autos = append(autos, n)
		}
		return ast.WalkContinue, nil
	})
	for _, b := range blocks {
		p.centeredImage(b)
	}
	for _, n := range images {
		p.image(n.(*ast.Image))
	}
	for _, n := range links {
		l := n.(*ast.Link)
		if p.standaloneVideo(l, string(l.Destination), plainText(l, p.source)) {
			continue
		}
		dest, kind := p.target(string(l.Destination))
		if kind == dropped {
			unwrap(l)
			continue
		}
		l.Destination = []byte(dest)
		l.Title = nil
		if kind == external {
			l.SetAttributeString("rel", p.rel())
		}
	}
	for _, n := range autos {
		a := n.(*ast.AutoLink)
		if p.standaloneVideo(a, string(a.URL(p.source)), string(a.Label(p.source))) {
			continue
		}
		if a.AutoLinkType == ast.AutoLinkURL && isWebURL(string(a.URL(p.source))) {
			a.SetAttributeString("rel", p.rel())
			continue
		}
		if p.untrusted && a.AutoLinkType == ast.AutoLinkEmail && validMailbox(string(a.Label(p.source))) {
			a.SetAttributeString("rel", p.rel())
			continue
		}
		// An email address or another scheme: the label as plain text.
		a.Parent().ReplaceChild(a.Parent(), a, ast.NewString(append([]byte(nil), a.Label(p.source)...)))
	}
}

// unwrap replaces a node by its children.
func unwrap(n ast.Node) {
	parent := n.Parent()
	for c := n.FirstChild(); c != nil; c = n.FirstChild() {
		parent.InsertBefore(parent, n, c)
	}
	parent.RemoveChild(parent, n)
}

// image renders an approved attachment, a video player, an image of the
// repository, or its alt text.
func (p linkPolicy) image(img *ast.Image) {
	alt := plainText(img, p.source)
	if alt == "" {
		alt = "image"
	}
	var caption string
	if alone(img) {
		caption = mediaCaption(decodeText(img.Title), alt)
	}
	if p.attachment != nil {
		if src := p.attachment(string(img.Destination)); src != "" {
			img.Parent().ReplaceChild(img.Parent(), img, &imageNode{class: "attachment", src: src, alt: alt, caption: caption})
			return
		}
	}
	if src, ok := p.videoTarget(string(img.Destination), true); ok {
		img.Parent().ReplaceChild(img.Parent(), img, &videoNode{src: src, alt: alt, caption: caption})
		return
	}
	if src, ok := p.imageTarget(string(img.Destination)); ok {
		img.Parent().ReplaceChild(img.Parent(), img, &imageNode{class: "repo-img", src: src, alt: alt, caption: caption})
		return
	}
	img.Parent().ReplaceChild(img.Parent(), img, &altSpan{alt: alt})
}

// imageTarget is the raw URL of a raster image of the repository. The name only
// selects candidates: the raw route sets the type from the bytes, with nosniff.
func (p linkPolicy) imageTarget(dest string) (string, bool) {
	if !p.repoImages || p.untrusted {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(dest))
	if err != nil || !imageExtension(u.Path) {
		return "", false
	}
	p.raw = true
	target, kind := p.target(dest)
	return target, kind == internal
}

func imageExtension(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return true
	default:
		return false
	}
}

type linkKind int

const (
	dropped linkKind = iota
	external
	internal
)

// target applies the link policy to a destination.
func (p linkPolicy) target(dest string) (string, linkKind) {
	dest = strings.TrimSpace(dest)
	if dest == "" || strings.ContainsAny(dest, "\x00\r\n\t\\") {
		return "", dropped
	}
	if p.untrusted {
		return untrustedTarget(dest)
	}
	if strings.HasPrefix(dest, "#") {
		frag := strings.ToLower(strings.TrimPrefix(dest, "#"))
		if frag == "" || strings.ContainsAny(frag, " \"'<>") {
			return "", dropped
		}
		return "#" + p.idPrefix + frag, internal
	}
	if strings.HasPrefix(dest, "//") {
		return "", dropped
	}
	u, err := url.Parse(dest)
	if err != nil {
		return "", dropped
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return "", dropped
		}
		return u.String(), external
	case "":
	default:
		return "", dropped
	}
	if u.Host != "" || u.Opaque != "" || u.Path == "" {
		return "", dropped
	}
	// A path in the repository: from the directory of the file, or from the
	// root when it starts with a slash. path.Clean on a rooted path never
	// leaves the root, so ../../ cannot climb out of the repository.
	var rel string
	if strings.HasPrefix(u.Path, "/") {
		rel = path.Clean(u.Path)
	} else {
		rel = path.Clean("/" + path.Join(p.dir, u.Path))
	}
	rel = strings.TrimPrefix(rel, "/")
	href := repoHref(p.repo)
	if rel != "" {
		route := "blob"
		if p.raw {
			route = "raw"
		}
		href = repoHref(p.repo, route, p.ref, rel)
	}
	if u.Fragment != "" {
		href += "#" + url.PathEscape(u.Fragment)
	}
	return href, internal
}

// untrustedTarget keeps absolute http and https links with a host, and mailto
// links to one plain address.
func untrustedTarget(dest string) (string, linkKind) {
	if strings.HasPrefix(dest, "//") {
		return "", dropped
	}
	u, err := url.Parse(dest)
	if err != nil {
		return "", dropped
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" || u.User != nil {
			return "", dropped
		}
		return u.String(), external
	case "mailto":
		if u.Opaque == "" || u.RawQuery != "" || !validMailbox(u.Opaque) {
			return "", dropped
		}
		return "mailto:" + u.Opaque, external
	}
	return "", dropped
}

// validMailbox tells whether s is a bare address: no space, quote, angle
// bracket, percent sign, comma or second at sign.
func validMailbox(s string) bool {
	local, host, ok := strings.Cut(s, "@")
	return ok && local != "" && host != "" && len(s) <= 254 &&
		!strings.ContainsAny(local+host, " \t\r\n\"'<>%,;?#\\@")
}

func isWebURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return false
	}
	sc := strings.ToLower(u.Scheme)
	return sc == "http" || sc == "https"
}

// captionWords is how many words make an alternative text a description rather
// than a name such as "Logo" or "Demo preview".
const captionWords = 3

// alone tells whether n is the only content of its paragraph, or of its item in
// a tight list: badges, linked images and images within a text take no caption.
func alone(n ast.Node) bool {
	parent := n.Parent()
	if parent == nil || parent.ChildCount() != 1 {
		return false
	}
	return parent.Kind() == ast.KindParagraph ||
		parent.Kind() == ast.KindTextBlock && parent.Parent().Kind() == ast.KindListItem
}

// mediaCaption is the description of a media: its title when it has one, else
// its alternative text when it reads as a sentence, not as a file name.
func mediaCaption(title, alt string) string {
	if title = strings.TrimSpace(title); title != "" {
		return title
	}
	if len(strings.Fields(alt)) < captionWords || imageExtension(alt) || videoExtension(alt) {
		return ""
	}
	return alt
}

// writeCaption writes the caption of a media, if any. It is a span, as the
// media sits in a paragraph, where a figure is not allowed.
func writeCaption(w util.BufWriter, caption, alt string) {
	if caption == "" {
		return
	}
	_, _ = w.WriteString(`<span class="md-cap"`)
	if caption == alt {
		// The media already carries this text for screen readers.
		_, _ = w.WriteString(` aria-hidden="true"`)
	}
	_, _ = w.WriteString(`>`)
	_, _ = w.Write(util.EscapeHTML([]byte(caption)))
	_, _ = w.WriteString(`</span>`)
}

// kindAlt is the kind of altSpan.
var kindAlt = ast.NewNodeKind("AltSpan")

// altSpan stands for an image: its alt text, in a span the stylesheet styles.
type altSpan struct {
	ast.BaseInline
	alt string
}

func (n *altSpan) Kind() ast.NodeKind { return kindAlt }

func (n *altSpan) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

// altRenderer renders altSpan nodes.
type altRenderer struct{}

func (altRenderer) RegisterFuncs(r renderer.NodeRendererFuncRegisterer) {
	r.Register(kindImage, renderImage)
	r.Register(kindCenter, renderCenter)
	r.Register(kindVideo, func(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			v := n.(*videoNode)
			_, _ = w.WriteString(`<video controls preload="metadata" src="`)
			_, _ = w.Write(util.EscapeHTML([]byte(v.src)))
			_, _ = w.WriteString(`" aria-label="`)
			_, _ = w.Write(util.EscapeHTML([]byte(v.alt)))
			_, _ = w.WriteString(`"></video>`)
			writeCaption(w, v.caption, v.alt)
		}
		return ast.WalkSkipChildren, nil
	})
	r.Register(kindAlt, func(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering {
			_, _ = w.WriteString(`<span class="alt">[`)
			_, _ = w.Write(util.EscapeHTML([]byte(n.(*altSpan).alt)))
			_, _ = w.WriteString(`]</span>`)
		}
		return ast.WalkContinue, nil
	})
}

// referencePattern matches ^N (groups 1-2), #N/!N (groups 3-4),
// and commit prefixes (groups 5-6). The preceding
// character is not part of a word; #N also rejects & and # so that numeric
// entities such as &#39; stay text.
var referencePattern = regexp.MustCompile(`(^|[^0-9A-Za-z_^])\^([1-9][0-9]{0,5})\b|(^|[^0-9A-Za-z_&#])[#!]([1-9][0-9]{0,9})\b|(^|[^0-9A-Za-z_])([0-9A-Fa-f]{7,40})\b`)

// quoteSource is the first paragraph of a quote that names the note it quotes.
var quoteSource = regexp.MustCompile(`^\^([1-9][0-9]{0,5})$`)

// quoteSources turns the first paragraph of a quote, when it is only ^N, into
// the source line of the quote: a link to the note that says who wrote it.
func quoteSources(doc ast.Node, source []byte, res refResolver) {
	if res.note == nil {
		return
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering || n.Kind() != ast.KindBlockquote {
			return ast.WalkContinue, nil
		}
		p, ok := n.FirstChild().(*ast.Paragraph)
		if !ok || p.Lines().Len() != 1 {
			return ast.WalkContinue, nil
		}
		line := p.Lines().At(0)
		m := quoteSource.FindSubmatch(bytes.TrimSpace(line.Value(source)))
		if m == nil {
			return ast.WalkContinue, nil
		}
		id := string(m[1])
		num, err := strconv.ParseInt(id, 10, 64)
		if err != nil {
			return ast.WalkContinue, nil
		}
		author, ok := res.note(num)
		if !ok {
			return ast.WalkContinue, nil
		}
		link := ast.NewLink()
		link.Destination = []byte("#c" + id)
		link.Title = []byte("note " + id)
		link.SetAttributeString("class", []byte("ref q-from"))
		text := ast.NewString([]byte(author + " wrote"))
		text.SetRaw(true)
		link.AppendChild(link, text)
		p.RemoveChildren(p)
		p.AppendChild(p, link)
		return ast.WalkContinue, nil
	})
}

// references changes only text segments; code and link labels never enter
// this function. New links deliberately bypass heading-prefix rewriting.
func references(t *ast.Text, source []byte, res refResolver) {
	parent := t.Parent()
	if parent == nil {
		return
	}
	value := t.Value(source)
	offset := 0
	for _, match := range referencePattern.FindAllSubmatchIndex(value, -1) {
		isNote := match[4] >= 0
		isCommit := match[12] >= 0
		var from, to int
		if isCommit {
			from, to = match[12], match[13]
		} else if isNote {
			from, to = match[4], match[5]
		} else {
			from, to = match[8], match[9]
		}
		if (isCommit && res.commits == nil) || (isNote && res.note == nil) || (!isNote && !isCommit && res.numbers == nil) {
			continue
		}
		id := string(value[from:to])
		n, err := strconv.ParseInt(id, 10, 64)
		if err != nil && !isCommit {
			continue
		}
		start := from - 1
		if isCommit {
			start = from
		}
		isMR := !isCommit && !isNote && value[start] == '!'
		if isMR && !res.mergeRequests {
			continue
		}
		// Markdown punctuation may split adjacent text into separate AST nodes.
		// Check the original preceding byte as well as the segment-local regex.
		if at := t.Segment.Start + start; at > 0 {
			prev := source[at-1]
			if referenceWord(prev) {
				continue
			}
			if isNote && prev == '^' || !isNote && (prev == '&' || prev == '#') || isCommit && strings.ContainsRune("/.:@%-", rune(prev)) {
				continue
			}
		}
		link := ast.NewLink()
		label := value[start:to]
		if isCommit {
			if at := t.Segment.Start + to; at < len(source) && (referenceWord(source[at]) || strings.ContainsRune("/", rune(source[at]))) {
				continue
			}
			href, short, ok := res.commits(id)
			if !ok {
				continue
			}
			link.Destination = []byte(href)
			label = []byte(short)
		} else if isNote {
			if _, ok := res.note(n); !ok {
				continue
			}
			link.Destination = []byte("#c" + id)
			link.Title = []byte("note " + id)
		} else {
			href, kind, ok := res.numbers(n)
			if !ok || isMR && kind != domain.NumberMergeRequest {
				continue
			}
			link.Destination = []byte(href)
			title := "issue "
			if kind == domain.NumberMergeRequest {
				title = "merge request "
			}
			link.Title = []byte(title + id)
		}
		if start > offset {
			parent.InsertBefore(parent, t, ast.NewTextSegment(text.NewSegment(t.Segment.Start+offset, t.Segment.Start+start)))
		}
		link.SetAttributeString("class", []byte("ref"))
		link.AppendChild(link, ast.NewString(label))
		parent.InsertBefore(parent, t, link)
		offset = to
	}
	if offset == 0 {
		return
	}
	tail := ast.NewTextSegment(text.NewSegment(t.Segment.Start+offset, t.Segment.Stop))
	tail.SetSoftLineBreak(t.SoftLineBreak())
	tail.SetHardLineBreak(t.HardLineBreak())
	parent.InsertBefore(parent, t, tail)
	parent.RemoveChild(parent, t)
}

// videoTarget uses the ordinary destination policy before restricting media origins.
func (p linkPolicy) videoTarget(dest string, requireExtension bool) (string, bool) {
	if p.untrusted {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(dest))
	if err != nil {
		return "", false
	}
	if requireExtension && !videoExtension(u.Path) {
		return "", false
	}
	p.raw = true
	target, kind := p.target(dest)
	if kind == dropped || strings.HasPrefix(target, "#") {
		return "", false
	}
	if kind == external && !mediapolicy.Allows(u, p.videoHosts) {
		return "", false
	}
	return target, true
}

func (p linkPolicy) standaloneVideo(n ast.Node, dest, label string) bool {
	// A link in a tight list stays a link: only a paragraph holds a player.
	if !alone(n) || n.Parent().Kind() != ast.KindParagraph {
		return false
	}
	u, err := url.Parse(dest)
	if err != nil || !mediapolicy.Allows(u, p.videoHosts) {
		return false
	}
	if !videoExtension(u.Path) && !githubAttachment(u) {
		return false
	}
	src, ok := p.videoTarget(dest, false)
	if !ok {
		return false
	}
	var title string
	if l, ok := n.(*ast.Link); ok {
		title = decodeText(l.Title)
	}
	// A bare URL is its own label, not a description.
	parent := n.Parent()
	parent.ReplaceChild(parent, n, &videoNode{src: src, alt: label, caption: mediaCaption(title, label)})
	return true
}

var kindVideo = ast.NewNodeKind("Video")

type videoNode struct {
	ast.BaseInline
	src, alt string
	// caption is the description shown under the video, "" for none.
	caption string
}

func (n *videoNode) Kind() ast.NodeKind            { return kindVideo }
func (n *videoNode) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

func videoExtension(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".webm", ".mov", ".m4v", ".ogv":
		return true
	default:
		return false
	}
}

// githubAttachment recognises only GitHub's extensionless attachment route,
// not arbitrary extensionless pages on a host that also serves video files.
func githubAttachment(u *url.URL) bool {
	if !strings.EqualFold(u.Hostname(), "github.com") {
		return false
	}
	id, ok := strings.CutPrefix(u.Path, "/user-attachments/assets/")
	return ok && id != "" && id != "." && id != ".." && !strings.Contains(id, "/") && path.Ext(id) == ""
}

func referenceWord(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' || b == '_' || b >= 128
}
