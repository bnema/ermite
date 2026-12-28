// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"net/url"
	"strings"

	"bnema.dev/ermite/internal/domain"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/util"
)

const attachmentImageLimit = 50

// attachmentImages memoizes lookups only for this page and repository.
func (s *Server) attachmentImages(ctx context.Context, repoID domain.RepoID) func(string) string {
	seen := make(map[string]string)
	return func(dest string) string {
		if s.cfg.Attachments == nil || repoID == "" {
			return ""
		}
		id, name, ok := attachmentImageTarget(dest, s.origin)
		if !ok {
			return ""
		}
		stored, found := seen[id]
		if !found {
			if len(seen) >= attachmentImageLimit {
				return ""
			}
			a, _, err := s.cfg.Attachments.GetWithVisibility(ctx, principal(ctx), id)
			if err == nil && a.RepoID == repoID {
				stored = a.Name
			}
			seen[id] = stored
		}
		if stored != name {
			return ""
		}
		return "/-/attachments/" + url.PathEscape(id) + "/" + url.PathEscape(stored)
	}
}

func attachmentImageTarget(dest, origin string) (id, name string, ok bool) {
	u, err := url.Parse(dest)
	if err != nil || u.Opaque != "" || u.User != nil || u.ForceQuery || u.RawQuery != "" || strings.Contains(dest, "#") {
		return "", "", false
	}
	if u.IsAbs() {
		if u.Host == "" || originOf(u) != origin {
			return "", "", false
		}
	} else if u.Host != "" || strings.HasPrefix(dest, "//") {
		return "", "", false
	}
	rest, ok := strings.CutPrefix(u.Path, "/-/attachments/")
	if !ok {
		return "", "", false
	}
	id, name, ok = strings.Cut(rest, "/")
	return id, name, ok && id != "" && id != "." && id != ".." && domain.ValidateAttachmentName(name) == nil
}

var kindImage = ast.NewNodeKind("ServedImage")

// imageNode is an image served by this instance: an attachment or a file of
// the repository.
type imageNode struct {
	ast.BaseInline
	// class must not be a class of the interface: "repo" is the card of a
	// repository.
	class, src, alt string
	// width is a width in pixels, "" for the size of the file.
	width string
	// caption is the description shown under the image, "" for none.
	caption string
}

func (*imageNode) Kind() ast.NodeKind              { return kindImage }
func (n *imageNode) Dump(source []byte, level int) { ast.DumpHelper(n, source, level, nil, nil) }

func renderImage(w util.BufWriter, _ []byte, n ast.Node, entering bool) (ast.WalkStatus, error) {
	if entering {
		img := n.(*imageNode)
		_, _ = w.WriteString(`<img class="` + img.class + `" src="`)
		_, _ = w.Write(util.EscapeHTML([]byte(img.src)))
		_, _ = w.WriteString(`" alt="`)
		_, _ = w.Write(util.EscapeHTML([]byte(img.alt)))
		if img.width != "" {
			_, _ = w.WriteString(`" width="`)
			_, _ = w.Write(util.EscapeHTML([]byte(img.width)))
		}
		_, _ = w.WriteString(`">`)
		writeCaption(w, img.caption, img.alt)
	}
	return ast.WalkSkipChildren, nil
}

// discussionImagesKey carries one repository-bound resolver through a page render.
type discussionImagesKey struct{}

func (s *Server) withDiscussionImages(ctx context.Context, id domain.RepoID) context.Context {
	return context.WithValue(ctx, discussionImagesKey{}, s.attachmentImages(ctx, id))
}

func discussionImages(ctx context.Context) func(string) string {
	resolve, _ := ctx.Value(discussionImagesKey{}).(func(string) string)
	return resolve
}
