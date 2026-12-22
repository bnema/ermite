// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"bytes"
	"strings"
	"testing"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"

	"github.com/a-h/templ"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func renderToString(t *testing.T, c templ.Component) string {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, c.Render(t.Context(), &b))
	return b.String()
}

// A live banner is the content of a status region that stays in the page: the
// empty slot of the page and the fragment of the stream are the same element
// (same id, role and marker), so that ermiteLive can replace the children and
// leave the region where a screen reader watches it.
func TestLiveSlotsAreStableStatusRegions(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		c    templ.Component
		id   string
		text string
	}{
		{"empty mr slot", LiveSlot("mr-notice"), "mr-notice", ""},
		{"mergeability slot, as sent by the stream", MRMergeabilityFragment(MergeabilityView{State: "up_to_date", Label: "Ready to merge", FFOk: true, MergeOk: true}), "mr-mergeability", "Ready to merge"},
		{"mr notice", MRNotice("a comment was added — reload", "/x/merge-requests/1"), "mr-notice", "a comment was added — reload"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := renderToString(t, tt.c)
			assert.True(t, strings.HasPrefix(got, `<div id="`+tt.id+`" class="live-slot" role="status" data-slot>`), got)
			if tt.text == "" {
				assert.True(t, strings.HasSuffix(got, "data-slot></div>"), "an empty slot has no child: %s", got)
			} else {
				assert.Contains(t, got, tt.text)
			}
			assert.True(t, strings.HasSuffix(got, "</div>"), got)
		})
	}
}

// The header's refs button is a link to the refs page, which the script turns
// into the dialog; the filters and the buttons that need scripts are marked.
func TestShellDegradesWithoutScripts(t *testing.T) {
	t.Parallel()
	l := Layout{Repo: "demo", Ref: "main", Short: "abc1234", Assets: Assets{}}
	got := renderToString(t, Header(l))
	assert.Contains(t, got, `<a class="btn ref" href="/demo/refs" data-fire="refs"`)
	assert.NotContains(t, got, "hx-on:click", "no handler is inlined in the header")
	assert.Contains(t, got, `class="btn search" data-js`)
	assert.NotContains(t, got, `data-fire="help"`, "the help button is in the footer only")
	assert.Contains(t, renderToString(t, Footer(l)), `class="foot-keys" data-js data-fire="help"`)
}

// Data reaches the scripts through data-* attributes, never spliced into an
// attribute that is evaluated.
func TestDiffControlsPassDataThroughAttributes(t *testing.T) {
	t.Parallel()
	files := renderToString(t, FileList([]DiffFile{{ID: "f1'x", Path: "a.go", Status: "M"}}))
	assert.NotContains(t, files, ":aria-current", "the file in view is marked by ermite.js")
	assert.NotContains(t, files, "f1'x'", "no id is spliced into a script")

	link := renderToString(t, viewLink(DiffView{Both: true, View: "split"}, "split", "Split", "d", "?view=split"))
	assert.Contains(t, link, `data-fire="split"`)
	assert.Contains(t, link, `this.dataset.view`)
	assert.NotContains(t, link, "=== 'split'")
}

// The push signal is intentionally constant-sized: diff work belongs to the
// subsequent windowed page request, not to each subscriber's event handler.
func TestMRPushedHeadSignal(t *testing.T) {
	t.Parallel()
	l := liveStream{s: &Server{}, repo: "demo", view: "mr", n: "1", ref: "feature", target: "main"}
	for _, tt := range []struct {
		ref  string
		want int
	}{{"refs/heads/feature", 1}, {"refs/heads/main", 0}, {"refs/heads/other", 0}} {
		fs, err := l.mrPushed(t.Context(), domain.PushEvent{Updates: []domain.RefUpdate{{Ref: tt.ref}}})
		require.NoError(t, err)
		require.Len(t, fs, tt.want)
		if tt.want > 0 {
			assert.Equal(t, "mr-head", fs[0].event)
			assert.Equal(t, `<div id="mr-head"></div>`, fs[0].html)
			assert.NotContains(t, fs[0].html, "the branch changed")
		}
	}
}

// Release pages refresh in place, and the summary reloads for its release fact,
// without putting notes or asset metadata in SSE payloads.
func TestReleaseLiveUpdates(t *testing.T) {
	releases := []domain.Event{domain.ReleasePublished{}, domain.ReleaseUpdated{}, domain.ReleaseDeleted{}, domain.ReleaseUnpublished{}}
	counts := []domain.Event{
		domain.MergeRequestOpened{}, domain.MergeRequestMerged{}, domain.MergeRequestClosed{},
		domain.IssueOpened{}, domain.IssueClosed{}, domain.IssueResolved{}, domain.IssueReopened{},
	}
	unrelated := []domain.Event{
		domain.PushEvent{}, domain.MergeRequestEdited{}, domain.MergeRequestReady{},
		domain.CommentAdded{}, domain.IssueEdited{}, domain.IssueCommented{},
	}
	cases := []struct {
		events []domain.Event
		view   string
		want   []fragment
	}{
		{releases, "releases", refresh},
		{releases, "release", refresh},
		{releases, "summary", refresh},
		{releases, "refs", nil},
		{releases, "mr", nil},
		{counts, "releases", refresh},
		{counts, "release", refresh},
		{unrelated, "releases", nil},
		{unrelated, "release", nil},
	}
	for _, c := range cases {
		for _, ev := range c.events {
			we := ports.WatchEvent{Event: ev}
			require.True(t, liveEvent(we), ev.EventKind())
			st := &liveStream{repo: "proj", view: c.view}
			got, err := st.render(t.Context(), we)
			require.NoError(t, err)
			assert.Equal(t, c.want, got, "%s on %s", ev.EventKind(), c.view)
		}
	}
}

// The summary, commits and refs pages refresh in place, without any service: a push
// reaches them without the merge request service.
func TestCommitsAndRefsLiveUpdates(t *testing.T) {
	refreshing := []domain.Event{
		domain.PushEvent{Updates: []domain.RefUpdate{{Ref: "refs/heads/other"}}},
		domain.MergeRequestOpened{}, domain.MergeRequestMerged{}, domain.MergeRequestClosed{},
		domain.IssueOpened{}, domain.IssueClosed{}, domain.IssueResolved{}, domain.IssueReopened{},
	}
	unrelated := []domain.Event{
		domain.JobUpdated{}, domain.MergeRequestEdited{}, domain.CommentAdded{}, domain.IssueEdited{},
	}
	srv := &Server{cfg: Config{Runs: mocks.NewRunService(t)}}
	for _, view := range []string{"summary", "commits", "refs"} {
		cases := map[string]struct {
			events []domain.Event
			want   []fragment
		}{"refreshing": {refreshing, refresh}, "unrelated": {unrelated, nil}}
		for _, c := range cases {
			for _, ev := range c.events {
				got, err := (&liveStream{s: srv, repo: "proj", view: view}).render(t.Context(), ports.WatchEvent{Event: ev})
				require.NoError(t, err)
				assert.Equal(t, c.want, got, "%s on %s", ev.EventKind(), view)
			}
		}
		for _, ev := range []domain.Event{domain.ReleasePublished{}, domain.ReleaseUpdated{}, domain.ReleaseDeleted{}, domain.ReleaseUnpublished{}} {
			got, err := (&liveStream{s: srv, repo: "proj", view: view}).render(t.Context(), ports.WatchEvent{Event: ev})
			require.NoError(t, err)
			if view == "summary" {
				assert.Equal(t, refresh, got)
			} else {
				assert.Empty(t, got)
			}
		}
		got, err := (&liveStream{s: srv, repo: "proj", view: view}).render(t.Context(), ports.WatchEvent{Event: domain.RunUpdated{}})
		require.NoError(t, err)
		if view != "refs" {
			assert.Equal(t, refresh, got)
		} else {
			assert.Empty(t, got)
		}
	}
}

// The region of each page is there also when it has no row, and the filter
// stays outside it.
func TestCommitsAndRefsLiveRegions(t *testing.T) {
	for _, c := range []struct {
		id, filter string
		page       templ.Component
	}{
		{"commit-list", `id="commit-filter"`, Commits(Layout{}, CommitsPage{})},
		{"ref-list", `id="ref-filter"`, Refs(Layout{}, RefsPage{})},
	} {
		got := renderToString(t, c.page)
		region := `<div id="` + c.id + `" data-live-region>`
		require.Contains(t, got, region)
		assert.Less(t, strings.Index(got, c.filter), strings.Index(got, region))
	}
}

// The regions of the CI pages are there also when empty, carry no out-of-band
// directive, and hold the notes, the pager and the outputs of their page.
func TestCILiveRegions(t *testing.T) {
	for _, p := range []ActionsPage{{}, {Disabled: []string{"wf.yml"}, Runs: []RunRow{{ID: "1"}}, More: "?page=x"}} {
		got := renderToString(t, Actions(Layout{LiveRegions: true}, p))
		_, region, found := strings.Cut(got, `<div id="run-list" data-live-region>`)
		require.True(t, found)
		assert.NotContains(t, got, "hx-swap-oob")
		if len(p.Runs) == 0 {
			assert.Contains(t, region, "no runs yet")
			continue
		}
		for _, want := range []string{"wf.yml", `id="run-1"`, "older runs"} {
			assert.Contains(t, region, want)
		}
	}
	for _, p := range []RunPage{{}, {WorkflowDisabled: true, Summaries: []JobSummaries{{Job: "summed"}}, Artifacts: &ArtifactsView{}}} {
		got := renderToString(t, RunDetail(Layout{LiveRegions: true, HasRail: true}, p))
		_, body, found := strings.Cut(got, `<div id="run-body" data-live-region>`)
		require.True(t, found)
		body, outputs, found := strings.Cut(body, `<div id="run-outputs" data-live-region>`)
		require.True(t, found)
		assert.NotContains(t, got, "hx-swap-oob")
		assert.NotContains(t, got, "run-notice")
		assert.Equal(t, p.WorkflowDisabled, strings.Contains(body, "this workflow is disabled"))
		assert.Equal(t, p.Artifacts != nil, strings.Contains(outputs, `id="run-artifacts"`))
		assert.Equal(t, p.Artifacts != nil, strings.Contains(outputs, "summed"))
	}
}

// The state of a job is one region, with the note of a job without log; the
// log stays outside it.
func TestJobLiveRegion(t *testing.T) {
	for _, note := range []string{"", "the job wrote no log."} {
		got := renderToString(t, Job(Layout{LiveRegions: true, HasRail: true}, JobPage{Note: note, JobRow: JobRow{Name: "build", Error: "boom"}}))
		_, rest, found := strings.Cut(got, `<div id="job-state-0" class="job-state" data-live-region>`)
		require.True(t, found)
		state, log, found := strings.Cut(rest, `<div id="job-log"`)
		require.True(t, found)
		assert.Contains(t, state, "build")
		assert.Contains(t, state, "boom")
		assert.Equal(t, note != "", strings.Contains(state, "the job wrote no log."))
		assert.NotContains(t, log, "data-live-region")
		assert.NotContains(t, log, "the job wrote no log.")
		assert.NotContains(t, got, "job-notice")
		assert.NotContains(t, got, "hx-swap-oob")
	}
}

// The id of the region follows the attempt of the job, so that a refresh that
// meets another attempt loads the whole page.
func TestJobRegionIDFollowsTheAttempt(t *testing.T) {
	id := func(attempt int32, state string) string {
		got := renderToString(t, Job(Layout{}, JobPage{JobRow: JobRow{Attempt: attempt, State: state}}))
		_, rest, found := strings.Cut(got, `<div id="job-state-`)
		require.True(t, found)
		n, _, _ := strings.Cut(rest, `"`)
		return n
	}
	assert.Equal(t, id(1, "running"), id(1, "success"))
	assert.NotEqual(t, id(1, "success"), id(2, "queued"))
}

// The README region is there also without a README; the rail and its rename
// form are refreshed as a whole.
func TestSummaryLiveRegion(t *testing.T) {
	for _, readme := range []*Readme{nil, {Name: "README.md", HTML: "<p>hello</p>"}} {
		got := renderToString(t, Summary(Layout{LiveRegions: true}, SummaryPage{Readme: readme}))
		assert.Contains(t, got, `<div id="summary-doc" data-live-region>`)
		assert.Equal(t, readme != nil, strings.Contains(got, "<p>hello</p>"))
	}
}

func TestIssueTransitionsRefreshMRRail(t *testing.T) {
	for _, ev := range []domain.Event{domain.IssueClosed{}, domain.IssueReopened{}, domain.IssueResolved{}} {
		t.Run(ev.EventKind(), func(t *testing.T) {
			l := liveStream{repo: "demo", view: "mr", n: "7"}
			fs, err := l.repoPage(t.Context(), ports.WatchEvent{Event: ev})
			require.NoError(t, err)
			require.Len(t, fs, 1)
			assert.Equal(t, "mr-notice", fs[0].event)
			assert.Contains(t, fs[0].html, "issues changed — reload")
			assert.Contains(t, fs[0].html, `/demo/merge-requests/7`)
		})
	}
}

func TestIssueTransitionsNoticeMROnce(t *testing.T) {
	l := liveStream{repo: "demo", view: "mr", n: "7"}
	var notices int
	for _, ev := range []domain.Event{domain.IssueResolved{}, domain.IssueResolved{}, domain.IssueReopened{}} {
		fs, err := l.repoPage(t.Context(), ports.WatchEvent{Event: ev})
		require.NoError(t, err)
		notices += len(fs)
	}
	assert.Equal(t, 1, notices)
}
