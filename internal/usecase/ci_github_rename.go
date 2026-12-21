// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"bytes"
	"context"
	"encoding/json"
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

func (r renamedURLs) matchesWorkflow(ref string) bool {
	n := len(r.oldFull)
	return len(ref) > n && ref[n] == '/' && strings.EqualFold(ref[:n], r.oldFull)
}

// url rewrites one URL of the former name; any other string is returned as it
// is. A prefix only matches a whole repository path: followed by nothing, "/",
// a URL template, a query, a fragment, or ".git" (alone or before one of
// those).
func (r renamedURLs) url(s string) string {
	for _, p := range r.prefixes {
		rest, ok := strings.CutPrefix(s, p[0])
		if !ok {
			continue
		}
		if pathEnds(strings.TrimPrefix(rest, ".git")) {
			return p[1] + rest
		}
	}
	return s
}

// pathEnds reports whether rest, what follows a repository path in a URL,
// starts a new part of it: nothing, a path, a URL template, a query or a
// fragment.
func pathEnds(rest string) bool {
	return rest == "" || strings.ContainsRune("/{?#", rune(rest[0]))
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
			case p.Key == "inputs":
				// Dispatch inputs belong to the caller, even when named url or *_url.
			case repoObj && p.Key == "full_name":
				val = expr.String(r.cur.full)
			case repoObj && p.Key == "name" && isStr && strings.EqualFold(string(s), r.oldName):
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
		case p.Key == "workflow_ref" && isStr && r.matchesWorkflow(string(str)):
			val = expr.String(r.cur.full + string(str[len(r.oldFull):]))
		case isStr && urlKey(p.Key):
			val = expr.String(r.url(string(str)))
		case p.Key == "event":
			val = r.value(val)
		}
		out.Add(p.Key, val)
	}
	return out
}

// contextsWithCurrentName returns the contexts of a job planned before its
// repository was renamed with the github context and the job keys under the
// name the repository has now (withCurrentName), when they name it otherwise:
// a job given to a runner after a rename gets the current name, as one planned
// after it does. Contexts that do not read are returned as they are.
func (c *CI) contextsWithCurrentName(contextsJSON string, current domain.RepoName) string {
	stored := contextsRepository(contextsJSON)
	r, renamed := c.renamedURLs(stored, current)
	if current.IsZero() || !renamed {
		return contextsJSON
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(contextsJSON), &m) != nil {
		return contextsJSON
	}
	v, err := expr.FromJSON(m["github"])
	gh, ok := v.(*expr.Dictionary)
	if err != nil || !ok {
		return contextsJSON
	}
	m["github"] = json.RawMessage(compactJSON(expr.ToJSON(c.withCurrentName(gh, current))))
	r.rewriteJobKeys(m)
	out, err := json.Marshal(m)
	if err != nil {
		return contextsJSON
	}
	return string(out)
}

// rewriteJobKeys sets, in the contexts m, the job keys that name the former
// name of r (jobKeys).
func (r renamedURLs) rewriteJobKeys(m map[string]json.RawMessage) {
	raw, ok := m["job"]
	if !ok {
		return
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil {
		return
	}
	if job := r.jobKeys(raw, keys); job != nil {
		if b, err := json.Marshal(job); err == nil {
			m["job"] = b
		}
	}
}

// calleeJobKeysWithCurrentName returns the contexts of a job of a workflow
// called from another repository of this server (calleeFull, "owner/name" as
// the call resolved it) with its job keys (workflow_ref, workflow_repository)
// under the name that repository has now, current. They are what the job's ID
// tokens give as job_workflow_ref.
func (c *CI) calleeJobKeysWithCurrentName(contextsJSON, calleeFull string, current domain.RepoName) string {
	r, renamed := c.renamedURLs(calleeFull, current)
	if current.IsZero() || !renamed {
		return contextsJSON
	}
	var m map[string]json.RawMessage
	if json.Unmarshal([]byte(contextsJSON), &m) != nil {
		return contextsJSON
	}
	r.rewriteJobKeys(m)
	out, err := json.Marshal(m)
	if err != nil {
		return contextsJSON
	}
	return string(out)
}

// assignedContexts are the contexts a job is given at its assignment: under
// the name its repository has now, and, for a job of a workflow called from
// another repository of this server, with the name that repository has now in
// its job keys. A called repository that is gone keeps the name of the call.
func (c *CI) assignedContexts(ctx context.Context, rs *runState, j domain.CIJob) (string, error) {
	out := c.contextsWithCurrentName(j.ContextsJSON, rs.run.Repo)
	sc := rs.scopeOf(j)
	if sc == nil || sc.Call == nil {
		return out, nil
	}
	call := sc.Call
	if call.RepoID == "" || call.RepoID == rs.repoID() || strings.Contains(call.Repository, "/") {
		return out, nil // github.com, a call stored before RepoID, or the run's own repository (above)
	}
	repo, ok, err := c.repoByID(ctx, call.RepoID)
	if err != nil || !ok {
		return out, err
	}
	return c.calleeJobKeysWithCurrentName(out, c.cfg.Owner+"/"+call.Repository, repo.Name), nil
}

// jobKeys rewrites the job keys that name the repository by its former name
// (workflow_ref, workflow_repository), in their order; nil when the keys do
// not read.
func (r renamedURLs) jobKeys(raw json.RawMessage, keys map[string]json.RawMessage) ordered {
	order, err := jsonKeyOrder(raw)
	if err != nil {
		return nil
	}
	out := make(ordered, 0, len(order))
	for _, k := range order {
		var val any = keys[k]
		var s string
		if json.Unmarshal(keys[k], &s) == nil {
			switch {
			case k == "workflow_repository" && strings.EqualFold(s, r.oldFull):
				val = r.cur.full
			case k == "workflow_ref" && r.matchesWorkflow(s):
				val = r.cur.full + s[len(r.oldFull):]
			}
		}
		out = append(out, pair{k, val})
	}
	return out
}

// jsonKeyOrder lists the keys of a JSON object in their order.
func jsonKeyOrder(raw json.RawMessage) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var keys []string
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, _ := t.(string)
		keys = append(keys, k)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return keys, nil
}
