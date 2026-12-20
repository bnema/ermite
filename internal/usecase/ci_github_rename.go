// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"strings"

	"bnema.dev/ermite-actions/expr"

	"bnema.dev/ermite/internal/domain"
)

// The github context of a run is stored once, when the run is created, with
// the name the repository had then. A job planned after a rename (the jobs of
// a re-run, or of an attempt still being planned) gets the name the repository
// has now everywhere: github.repository, the URLs and names of the event
// payload, workflow_ref. So does everything else the job is given from the
// name: its job context (jobKeys), its cache scope, the archive tokens of its
// actions and its ID tokens, which read the contexts of the job. A job planned
// before the rename keeps the contexts it was planned with.
//
// Only the keys that carry the name change: numeric ids and node ids are
// derived from the repository ID or stay as they were, and texts written by
// users (commit messages, titles, descriptions) are never touched.

// renamedURLs maps the URL prefixes of a former name of a repository to the
// ones of its current name.
type renamedURLs struct {
	oldFull, oldName string
	cur              ghURLs
	// prefixes are pairs of (old, new) URL prefixes, longest first.
	prefixes [][2]string
}

func (c *CI) renamedURLs(oldFull string, current domain.RepoName) (renamedURLs, bool) {
	cur := c.urls(domain.Repo{Name: current})
	_, oldName, ok := strings.Cut(oldFull, "/")
	if !ok || oldName == "" || oldFull == cur.full {
		return renamedURLs{}, false
	}
	oldFullPath := cur.owner + "/" + oldName // the owner never changes
	return renamedURLs{
		oldFull: oldFull, oldName: oldName, cur: cur,
		prefixes: [][2]string{
			{cur.api + "/repos/" + oldFullPath, cur.api + "/repos/" + cur.full},
			{"git://" + cur.host + "/" + oldFullPath, "git://" + cur.host + "/" + cur.full},
			{"git@" + cur.host + ":" + oldFullPath, "git@" + cur.host + ":" + cur.full},
			{cur.server + "/" + oldFullPath, cur.repo},
		},
	}, true
}

// url rewrites one URL of the former name; any other string is returned as it
// is. A prefix only matches a whole repository path: followed by nothing, "/",
// a URL template, or ".git".
func (r renamedURLs) url(s string) string {
	for _, p := range r.prefixes {
		rest, ok := strings.CutPrefix(s, p[0])
		if !ok {
			continue
		}
		if rest == "" || rest == ".git" || strings.HasPrefix(rest, "/") || strings.HasPrefix(rest, "{") {
			return p[1] + rest
		}
	}
	return s
}

// urlKey reports whether a key of the payload holds a URL of the repository.
func urlKey(k string) bool {
	return k == "url" || k == "compare" || strings.HasSuffix(k, "_url") || k == "repositoryUrl"
}

// value rewrites a value of the payload: the URL keys of every object, and the
// name and full name of the repository objects (those whose full_name is the
// former one).
func (r renamedURLs) value(v expr.Value) expr.Value {
	switch x := v.(type) {
	case *expr.Array:
		items := x.Items()
		for i, it := range items {
			items[i] = r.value(it)
		}
		return expr.NewArray(items...)
	case *expr.Dictionary:
		repoObj := false
		if f, ok := x.Get("full_name"); ok {
			s, isStr := f.(expr.String)
			repoObj = isStr && strings.EqualFold(string(s), r.oldFull)
		}
		out := expr.NewDictionary()
		for _, p := range x.Pairs() {
			val := p.Value
			s, isStr := val.(expr.String)
			switch {
			case repoObj && p.Key == "full_name":
				val = expr.String(r.cur.full)
			case repoObj && p.Key == "name" && isStr && string(s) == r.oldName:
				val = expr.String(r.cur.name)
			case isStr && urlKey(p.Key):
				val = expr.String(r.url(string(s)))
			default:
				val = r.value(val)
			}
			out.Add(p.Key, val)
		}
		return out
	}
	return v
}

// withCurrentName returns the github context gh with the name-based keys set
// from current, the name the repository has now, when the context was stored
// under another one; gh itself otherwise.
func (c *CI) withCurrentName(gh *expr.Dictionary, current domain.RepoName) *expr.Dictionary {
	if current.IsZero() {
		return gh
	}
	v, ok := gh.Get("repository")
	s, isStr := v.(expr.String)
	if !ok || !isStr {
		return gh // a context without a repository (a dependency run): nothing named
	}
	r, renamed := c.renamedURLs(string(s), current)
	if !renamed {
		return gh
	}
	out := expr.NewDictionary()
	for _, p := range gh.Pairs() {
		val := p.Value
		str, isStr := val.(expr.String)
		switch {
		case p.Key == "repository":
			val = expr.String(r.cur.full)
		case p.Key == "workflow_ref" && isStr && strings.HasPrefix(string(str), r.oldFull+"/"):
			val = expr.String(r.cur.full + strings.TrimPrefix(string(str), r.oldFull))
		case isStr && urlKey(p.Key):
			val = expr.String(r.url(string(str)))
		case p.Key == "event":
			val = r.value(val)
		}
		out.Add(p.Key, val)
	}
	return out
}
