// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bytes"
	"regexp"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/util"
	"golang.org/x/net/html"
)

// imageWidth is a width in pixels.
var imageWidth = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)

// captionMinWidth is the narrowest centred image that takes a caption.
const captionMinWidth = 400

// centeredImage replaces the one form of raw HTML that is read, a centred image
// of the repository, by nodes of our own:
//
//	<p align="center"><img src="logo.png" alt="Logo" width="96"></p>
//
// Nothing of the source is copied to the page. Any other HTML block stays as it
// is, and the renderer drops it.
func (p linkPolicy) centeredImage(block *ast.HTMLBlock) {
	if !p.repoImages || p.untrusted {
		return
	}
	attrs, ok := centeredImageAttrs(block.Lines().Value(p.source))
	if !ok {
		return
	}
	src, ok := p.imageTarget(attrs["src"])
	if !ok {
		return
	}
	alt := strings.TrimSpace(attrs["alt"])
	if alt == "" {
		alt = "image"
	}
	var caption string
	// A small centred image is a logo, which needs no caption.
	if w, err := strconv.Atoi(attrs["width"]); err != nil || w >= captionMinWidth {
		caption = mediaCaption("", alt)
	}
	center := &centerNode{}
	center.AppendChild(center, &imageNode{class: "repo-img", src: src, alt: alt, width: attrs["width"], caption: caption})
	block.Parent().ReplaceChild(block.Parent(), block, center)
}

// centeredImageAttrs returns the attributes of the image when source is exactly
// a centred paragraph around one image, with no other element, text, comment or
// attribute.
func centeredImageAttrs(source []byte) (map[string]string, bool) {
	z := html.NewTokenizer(bytes.NewReader(source))
	// next is the next token that is not white space.
	next := func() html.Token {
		for {
			z.Next()
			t := z.Token()
			if t.Type != html.TextToken || strings.TrimSpace(t.Data) != "" {
				return t
			}
		}
	}
	p := next()
	if p.Type != html.StartTagToken || p.Data != "p" || len(p.Attr) != 1 ||
		p.Attr[0].Key != "align" || !strings.EqualFold(p.Attr[0].Val, "center") {
		return nil, false
	}
	img := next()
	if (img.Type != html.StartTagToken && img.Type != html.SelfClosingTagToken) || img.Data != "img" {
		return nil, false
	}
	attrs := make(map[string]string, len(img.Attr))
	for _, a := range img.Attr {
		switch {
		case a.Key == "src", a.Key == "alt":
		case a.Key == "width" && imageWidth.MatchString(a.Val):
		default:
			return nil, false
		}
		attrs[a.Key] = a.Val
	}
	// The end tag is compared as written: the tokenizer drops its attributes.
	if next().Type != html.EndTagToken || !bytes.EqualFold(z.Raw(), []byte("</p>")) {
		return nil, false
	}
	// The tokenizer also ends on a tag left unfinished, which Raw then holds.
	return attrs, next().Type == html.ErrorToken && len(z.Raw()) == 0
}

var kindCenter = ast.NewNodeKind("Center")

// centerNode is a centred paragraph.
type centerNode struct{ ast.BaseBlock }

func (*centerNode) Kind() ast.NodeKind              { return kindCenter }
func (n *centerNode) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

func renderCenter(w util.BufWriter, _ []byte, _ ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		// An attribute, not a style: the CSP forbids style="".
		_, _ = w.WriteString(`<p align="center">`)
	} else {
		_, _ = w.WriteString("</p>\n")
	}
	return ast.WalkContinue, nil
}
