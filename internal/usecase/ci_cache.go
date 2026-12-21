// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"encoding/json"
	"slices"
	"strings"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// The scope of a job in the cache the runner serves (CI-3 D8, CI-4 D4), sent as
// Job.cache. Entries are keyed by repository and ref, as on GitHub: a job
// restores from the ref of its run, then the base branch of a merge request,
// then the default branch, and saves under the ref of its run.
//
// An entry carries the trust of the run that saved it, because restoring it
// runs what it holds (node_modules, a build cache): a trusted run (secrets,
// write token) must never restore what an untrusted one saved. The runner
// treats the refs of Job.cache as names (it checks "refs/..." only), so the
// server keeps two namespaces:
//
//   - a trusted run saves under its ref, refs/heads/x, and restores trusted
//     entries only;
//   - an untrusted run saves under refs/untrusted/heads/x, never under the
//     default branch (not even in its own namespace: nothing saved there would
//     ever be restored by a run that should), and restores both kinds, its own
//     namespace first at each level.
//
// A pull_request_target run is on the default branch but runs for a merge
// request: it saves nothing (the runner then sets ACTIONS_CACHE_MODE=read) and
// restores the default branch alone, never the merge ref, whose entries the
// pull_request runs of the request save from the head's code. GitHub makes
// these runs read-only on the default branch too.
//
// Every runner that serves a cache (ermite-runner v0.3.0 and later) honours
// Job.cache, which the server always sends; entries saved before it did were
// saved under the plain refs whatever the trust of the run. Runners that know
// Job.cache.repository_id key the cache by the repository ID, so a renamed
// repository keeps its cache and a new repository under an old name starts
// empty; older runners key it by Job.cache.repository ("owner/name"), which
// the server keeps sending.

// untrustedPrefix starts the refs the entries of untrusted runs are saved
// under. No run is ever on such a ref: runs are on refs/heads, refs/tags and
// refs/pull.
const untrustedPrefix = "refs/untrusted/"

// untrustedRef is the ref an untrusted run saves ref's entries under.
func untrustedRef(ref string) string { return untrustedPrefix + strings.TrimPrefix(ref, "refs/") }

// cacheLinks are the facts of the github context of a run that its cache scope
// needs.
type cacheLinks struct {
	BaseRef string `json:"base_ref"`
	Event   struct {
		Repository struct {
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
	} `json:"event"`
}

// repoFullName is the owner/repo name the runner knows a repository by.
func (c *CI) repoFullName(repo domain.RepoName) string { return c.cfg.Owner + "/" + repo.String() }

// contextsRepository is github.repository in the contexts of a job, "" when
// they have none.
func contextsRepository(contextsJSON string) string {
	var ctxs struct {
		GitHub struct {
			Repository string `json:"repository"`
		} `json:"github"`
	}
	if json.Unmarshal([]byte(contextsJSON), &ctxs) != nil {
		return ""
	}
	return ctxs.GitHub.Repository
}

// cacheScope is the scope of the jobs of a run (an attempt: a re-run that
// lowers the trust lowers the scope); src is what the run was created from: its
// github context gives the default branch of that moment, its RepoID the
// repository the cache is keyed by. A job of a workflow called from another
// repository keeps the scope of the run's repository.
func (c *CI) cacheScope(run domain.CIRun, src *domain.CIRunSource) ports.JobCache {
	if run.IsDeps() {
		return ports.JobCache{Repository: c.repoFullName(run.Repo), RepositoryID: src.RepoID, WriteRef: domain.DepsCacheRef, ReadRefs: []string{domain.DepsCacheRef}}
	}
	var l cacheLinks
	_ = json.Unmarshal([]byte(src.GithubJSON), &l) // a context that does not read: no default branch known
	sc := ports.JobCache{Repository: c.repoFullName(run.Repo), RepositoryID: src.RepoID}
	def := ""
	if l.Event.Repository.DefaultBranch != "" {
		def = "refs/heads/" + l.Event.Repository.DefaultBranch
	}
	read := func(ref string) {
		if ref == "" {
			return
		}
		if !run.TrustedNow() && ref != def { // never saved under the default branch
			sc.ReadRefs = appendNew(sc.ReadRefs, untrustedRef(ref))
		}
		sc.ReadRefs = appendNew(sc.ReadRefs, ref)
	}
	switch {
	case run.Event == eventPullTarget:
		// Read-only, the default branch only.
		if def != "" {
			sc.ReadRefs = []string{def}
		}
		return sc
	case run.TrustedNow():
		sc.WriteRef = run.Ref
	case def != "" && run.Ref != def:
		sc.WriteRef = untrustedRef(run.Ref)
	}
	read(run.Ref)
	if l.BaseRef != "" {
		read("refs/heads/" + l.BaseRef)
	}
	read(def)
	return sc
}

// appendNew appends ref unless refs has it.
func appendNew(refs []string, ref string) []string {
	if slices.Contains(refs, ref) {
		return refs
	}
	return append(refs, ref)
}
