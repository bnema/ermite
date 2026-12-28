// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func attachmentMarkdownServer(t *testing.T) (*Server, *mocks.AttachmentReader) {
	t.Helper()
	reader := mocks.NewAttachmentReader(t)
	return newTestServer(t, Config{PublicURL: "https://forge.example", Repos: mocks.NewRepoService(t), Browse: mocks.NewBrowseService(t), Attachments: reader}), reader
}

func TestDiscussionAttachmentImages(t *testing.T) {
	s, reader := attachmentMarkdownServer(t)
	reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), "own").Return(domain.Attachment{RepoID: "repo", Name: "shot.gif"}, domain.VisibilityPublic, nil).Twice()
	reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), "other").Return(domain.Attachment{RepoID: "elsewhere", Name: "shot.gif"}, domain.VisibilityPublic, nil).Twice()
	src := []byte(`![own "alt"](https://forge.example/-/attachments/own/shot.gif "title")
![relative](/-/attachments/own/shot.gif)
![wrong name](/-/attachments/own/other.gif)
![foreign repo](/-/attachments/other/shot.gif)
![external](https://elsewhere.example/-/attachments/own/shot.gif)
![scheme relative](//forge.example/-/attachments/own/shot.gif)
![script](javascript:alert(1))
![data](data:image/gif;base64,AAAA)
<img src="/-/attachments/own/shot.gif" style="color:red" width="10" height="10">
`)
	render := func(id domain.RepoID) string {
		h, err := s.md.renderDiscussion(src, "demo", "main", "desc-", refResolver{}, s.attachmentImages(t.Context(), id))
		require.NoError(t, err)
		return string(h)
	}
	got := render("repo")
	assert.Equal(t, 2, strings.Count(got, "<img "))
	assert.Contains(t, got, `<img class="attachment" src="/-/attachments/own/shot.gif" alt="own &quot;alt&quot;">`)
	for _, attr := range []string{"title=", "style=", "width=", "height="} {
		assert.NotContains(t, got, attr)
	}
	assert.NotContains(t, render("replacement"), "<img ")
}

func TestDiscussionAttachmentImageCaption(t *testing.T) {
	s, reader := attachmentMarkdownServer(t)
	reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), "own").Return(domain.Attachment{RepoID: "repo", Name: "shot.gif"}, domain.VisibilityPublic, nil).Once()
	got, err := s.md.renderDiscussion([]byte("![two split panes](/-/attachments/own/shot.gif)"), "demo", "main", "desc-", refResolver{}, s.attachmentImages(t.Context(), "repo"))
	require.NoError(t, err)
	assert.Contains(t, string(got), `alt="two split panes"><span class="md-cap" aria-hidden="true">two split panes</span>`)
}

func TestDiscussionAttachmentImageBudget(t *testing.T) {
	s, reader := attachmentMarkdownServer(t)
	var src strings.Builder
	for i := range attachmentImageLimit + 1 {
		id := fmt.Sprintf("id%d", i)
		if i < attachmentImageLimit {
			reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), id).Return(domain.Attachment{RepoID: "repo", Name: "shot.gif"}, domain.VisibilityPublic, nil).Once()
		}
		fmt.Fprintf(&src, "![x](/-/attachments/%s/shot.gif)\n", id)
	}
	src.WriteString("![again](/-/attachments/id0/shot.gif)")
	got, err := s.md.renderDiscussion([]byte(src.String()), "demo", "main", "desc-", refResolver{}, s.attachmentImages(t.Context(), "repo"))
	require.NoError(t, err)
	assert.Equal(t, attachmentImageLimit+1, strings.Count(string(got), "<img "))
	assert.NotContains(t, string(got), "/id50/")
}

func TestAttachmentImagesInDiscussionViews(t *testing.T) {
	s, reader := attachmentMarkdownServer(t)
	reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), "own").Return(domain.Attachment{RepoID: "repo", Name: "shot.gif"}, domain.VisibilityPublic, nil).Twice()
	d := &repoData{repo: ports.RepoView{Repo: domain.Repo{ID: "repo", Name: repoName(t, "demo")}}}
	const src = "![x](/-/attachments/own/shot.gif)"
	const img = `<img class="attachment" src="/-/attachments/own/shot.gif" alt="x">`
	ctx := s.withDiscussionImages(t.Context(), d.repo.ID)
	text, err := domain.ParsePlainText(src)
	require.NoError(t, err)
	body, err := domain.ParseIssueBody(src)
	require.NoError(t, err)
	var p MRPage
	require.NoError(t, s.mrFacts(ctx, httptest.NewRequest("GET", "/", nil), d, &p, ports.MergeRequestDetail{MergeRequest: domain.MergeRequest{Description: text}}))
	assert.Contains(t, string(p.Desc), img)
	h, err := s.issueBody(ctx, d, domain.Issue{Body: body})
	require.NoError(t, err)
	assert.Contains(t, string(h), img)
	h, err = s.issueBody(ctx, d, domain.Issue{Body: body, External: true})
	require.NoError(t, err)
	assert.NotContains(t, string(h), "<img ")
	comments := s.issueCommentViews(ctx, d, []domain.IssueComment{{ID: 1, Text: body}})
	require.Len(t, comments, 1)
	assert.Contains(t, string(comments[0].Body), img)
	s.placeComments(s.withDiscussionImages(ctx, d.repo.ID), &p, d.name(), 1, []domain.Comment{{ID: 1, Text: text}}, "", false, false, nil)
	require.Len(t, p.General, 1)
	assert.Contains(t, string(p.General[0].Body), img)
	assert.Contains(t, string(p.General[0].BodySplit), img)
}

func TestDiscussionVideoFallback(t *testing.T) {
	m := newMarkdown("clips.example")
	for _, tc := range []struct{ destination, src string }{
		{"clips/demo.mp4", "/demo/raw/main/clips/demo.mp4"},
		{"https://clips.example/demo.mp4", "https://clips.example/demo.mp4"},
	} {
		t.Run(tc.destination, func(t *testing.T) {
			source := []byte("![demo](" + tc.destination + ")")
			h, err := m.renderDiscussion(source, "demo", "main", "desc-", refResolver{}, func(string) string { return "" })
			require.NoError(t, err)
			assert.Contains(t, string(h), `<video controls preload="metadata" src="`+tc.src+`" aria-label="demo"></video>`)
			untrusted, err := m.renderUntrusted(source, "desc-", nil)
			require.NoError(t, err)
			assert.NotContains(t, string(untrusted), "<video")
		})
	}
}

func TestDiscussionAttachmentBudgetAcrossPage(t *testing.T) {
	for _, page := range []string{"issue", "MR"} {
		t.Run(page, func(t *testing.T) {
			s, reader := attachmentMarkdownServer(t)
			d := &repoData{repo: ports.RepoView{Repo: domain.Repo{ID: "repo", Name: repoName(t, "demo")}}}
			ctx := s.withDiscussionImages(t.Context(), d.repo.ID)
			reader.EXPECT().GetWithVisibility(mock.Anything, domain.Anonymous(), mock.Anything).
				Return(domain.Attachment{RepoID: "repo", Name: "shot.gif"}, domain.VisibilityPublic, nil).Times(50)
			documents := make([]string, 4)
			for i := range documents {
				var src strings.Builder
				for n := range 20 {
					fmt.Fprintf(&src, "![x](/-/attachments/id%d/shot.gif)\n", i*20+n)
				}
				documents[i] = src.String()
			}
			if page == "issue" {
				assertIssueAttachmentBudget(t, s, ctx, d, documents)
				return
			}
			assertMRAttachmentBudget(t, s, ctx, d, documents)
		})
	}
}

func assertIssueAttachmentBudget(t *testing.T, s *Server, ctx context.Context, d *repoData, docs []string) {
	t.Helper()
	body, err := domain.ParseIssueBody(docs[0])
	require.NoError(t, err)
	html, err := s.issueBody(ctx, d, domain.Issue{Body: body})
	require.NoError(t, err)
	assert.Equal(t, 20, strings.Count(string(html), "<img "))
	var comments []domain.IssueComment
	for i, doc := range docs[1:] {
		text, err := domain.ParseIssueBody(doc)
		require.NoError(t, err)
		comments = append(comments, domain.IssueComment{ID: int64(i + 1), Text: text})
	}
	views := s.issueCommentViews(ctx, d, comments)
	require.Len(t, views, 3)
	for i, want := range []int{20, 10, 0} {
		assert.Equal(t, want, strings.Count(string(views[i].Body), "<img "))
	}
}

func assertMRAttachmentBudget(t *testing.T, s *Server, ctx context.Context, d *repoData, docs []string) {
	t.Helper()
	desc, err := domain.ParsePlainText(docs[0])
	require.NoError(t, err)
	var p MRPage
	require.NoError(t, s.mrFacts(ctx, httptest.NewRequest("GET", "/", nil), d, &p, ports.MergeRequestDetail{MergeRequest: domain.MergeRequest{Description: desc}}))
	assert.Equal(t, 20, strings.Count(string(p.Desc), "<img "))
	var comments []domain.Comment
	for i, doc := range docs[1:] {
		text, err := domain.ParsePlainText(doc)
		require.NoError(t, err)
		comments = append(comments, domain.Comment{ID: int64(i + 1), Text: text})
	}
	s.placeComments(ctx, &p, d.name(), 1, comments, "", false, false, nil)
	require.Len(t, p.General, 3)
	for i, want := range []int{20, 10, 0} {
		assert.Equal(t, want, strings.Count(string(p.General[i].Body), "<img "))
		assert.Equal(t, want, strings.Count(string(p.General[i].BodySplit), "<img "))
	}
}
