// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// rekeyPending are the per-repository key prefixes still named by the
// repository name, each followed by <name> or <name>/. Each later task of the
// re-key moves a family from here to rekeyFamilies; the last one leaves this
// list empty and asserts so.
var rekeyPending = []string{
	// merge requests
	mrPrefix, commentPrefix, readPrefix, mrOpenPrefix, mrTargetPrefix, mergePrefix, seqPrefix, mrRefPrefix,
	// issues
	issuePrefix, issueCommentPrefix, issueOpenPrefix, issueEventPrefix, mrEventPrefix, issueRefPrefix, pendingPrefix,
	// CI
	runPrefix, checkPrefix, runNumPrefix, concurPrefix, concurMarkPrefixAll, implicitConcurPrefix, implicitMarkPrefix,
	refTipPrefix, workflowOffPrefix, repoTokenRepoPrefix, artifactPrefix, artifactUsePrefix,
	// CI settings
	secretPrefix + "r/", variablePrefix + "r/", secretPrefix + "e/", variablePrefix + "e/", envPrefix,
	// releases
	"rel/", "reltag/", "relassets/", "reluse/", "rellatest/",
	// mirror, dependencies, languages, traffic
	mirrorRepoPrefix, mirrorStatePrefix, mirrorSnapshotPrefix, depsPendPrefix, depsIgnPrefix, languagesPrefix,
	trafficUniquePrefix, trafficAggPrefix,
}

// rekeyByGlobalID are the prefixes of keys that Delete removes with the
// repository but that are named by a global ID (run, job, token, artifact,
// release), never by the repository: they stay as they are.
var rekeyByGlobalID = []string{
	runSrcPrefix, openPrefix, jobPrefix, jobCtxPrefix, readyPrefix, activePrefix, jobTokPrefix, annotPrefix,
	repoTokenPrefix, repoTokenHashPrefix, repoTokenJobPrefix, resolutionPrefix,
	artifactIDPrefix, artifactBlkPrefix, "relid/", "relasset/",
}

// rekeyProbe names the repository of the inventory test: no prefix or global
// ID contains it, so a key holding it is a key named by the repository.
const rekeyProbe = "rekeyprobe"

// Every key the Delete inventory finds for a repository is either moved by a
// registered family, still named by the repository (rekeyPending), or named by
// a global ID (rekeyByGlobalID). Every listed prefix is exercised, and every
// key of the store that names the repository is in the inventory.
func TestRekeyCoversTheDeleteInventory(t *testing.T) {
	ctx := context.Background()
	s := openInternal(t)
	repo := mustRepoName(t, rekeyProbe)
	fillEveryFamily(t, s, repo)
	snap := s.db.Snapshot(ctx)

	inventory := repoDataKeys(ctx, snap, repo)
	registered := map[string]string{}
	for _, f := range rekeyFamilies {
		for k := range f.keys(ctx, snap, repo) {
			registered[string(k)] = f.name
		}
	}
	hit := map[string]bool{}
	inInventory := map[string]bool{}
	for _, raw := range inventory {
		k := string(raw)
		if _, ok := snap.Get(ctx, raw); !ok {
			continue // listed for deletion but absent: nothing to move
		}
		inInventory[k] = true
		if _, ok := registered[k]; ok {
			continue
		}
		if p, ok := namedPrefix(k, rekeyPending); ok {
			hit[p] = true
			continue
		}
		if p, ok := globalPrefix(k, rekeyByGlobalID); ok {
			assert.NotContains(t, k, rekeyProbe, "a key under a global ID prefix names the repository")
			hit[p] = true
			continue
		}
		t.Errorf("key %q of the Delete inventory is in no rekey family, nor in rekeyPending or rekeyByGlobalID", k)
	}
	for _, p := range slices.Concat(rekeyPending, rekeyByGlobalID) {
		assert.True(t, hit[p], "prefix %q has no record: extend fillEveryFamily", p)
	}
	for k := range snap.Prefix(ctx, nil) {
		ks := string(k)
		if !strings.Contains(ks, rekeyProbe) || ks == string(repoKey(repo)) || strings.HasPrefix(ks, journalPrefix) {
			continue
		}
		assert.True(t, inInventory[ks], "key %q names the repository but Delete does not list it", ks)
	}
}

// namedPrefix returns the prefix of prefixes that names the key by repository:
// <prefix><name> or <prefix><name>/....
func namedPrefix(key string, prefixes []string) (string, bool) {
	for _, p := range prefixes {
		rest, ok := strings.CutPrefix(key, p+rekeyProbe)
		if ok && (rest == "" || rest[0] == '/') {
			return p, true
		}
	}
	return "", false
}

func globalPrefix(key string, prefixes []string) (string, bool) {
	for _, p := range prefixes {
		if strings.HasPrefix(key, p) {
			return p, true
		}
	}
	return "", false
}

var rekeyCreated = time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)

// fillEveryFamily stores at least one record of every family of the Delete
// inventory for the repository, through the store's own writers.
func fillEveryFamily(t *testing.T, s *Store, repo domain.RepoName) {
	t.Helper()
	ctx := context.Background()
	at := rekeyCreated
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: at, Settings: domain.DefaultRepoSettings()}))
	oid := func(c string) domain.ObjectID {
		id, err := domain.ParseObjectID(strings.Repeat(c, 40))
		require.NoError(t, err)
		return id
	}

	// Merge requests and issues, with their comments, indexes and links.
	mrs := s.MergeRequests()
	title, err := domain.ParseMRTitle("t")
	require.NoError(t, err)
	desc, err := domain.ParsePlainText("d")
	require.NoError(t, err)
	mr, err := mrs.Create(ctx, domain.MergeRequest{Repo: repo, Title: title, Description: desc, Source: "feat/x", Target: "main", State: domain.MRStateOpen, Author: "a", CreatedAt: at, UpdatedAt: at})
	require.NoError(t, err)
	mr.CommentSeq = 1
	text, err := domain.ParsePlainText("note")
	require.NoError(t, err)
	require.NoError(t, mrs.SaveComment(ctx, mr, domain.Comment{ID: 1, Author: "a", Path: "a.txt", Line: 1, Side: domain.SideNew, CommitID: oid("d"), Text: text, CreatedAt: at}))
	require.NoError(t, mrs.SetRead(ctx, repo, mr.Number, oid("a")))
	require.NoError(t, mrs.PutMergeability(ctx, domain.Mergeability{Repo: repo, Number: mr.Number, State: domain.MergeabilityUpToDate, TargetID: oid("a"), HeadID: oid("b"), CheckedAt: at}))

	is := s.Issues()
	ititle, err := domain.ParseIssueTitle("i")
	require.NoError(t, err)
	body, err := domain.ParseIssueBody("b")
	require.NoError(t, err)
	issue, err := is.Create(ctx, domain.Issue{Repo: repo, Title: ititle, Body: body, State: domain.IssueStateOpen, Author: "a", CreatedAt: at, UpdatedAt: at})
	require.NoError(t, err)
	issue.CommentSeq = 1
	require.NoError(t, is.SaveComment(ctx, issue, domain.IssueComment{ID: 1, Author: "a", Text: body, CreatedAt: at}))
	_, _, err = s.IssueLinks().ReplaceLinks(ctx, repo, mr.Number, []int64{issue.Number}, []int64{issue.Number}, ports.ReferenceEvent{Actor: "a", At: at})
	require.NoError(t, err)
	pid, err := domain.NewPendingIssueID()
	require.NoError(t, err)
	require.NoError(t, s.PendingIssues().Put(ctx, domain.PendingIssue{ID: pid, Repo: repo, Title: ititle, Body: body, Author: "a", CreatedAt: at, IPHash: bytes.Repeat([]byte{7}, domain.IPHashLen)}))

	fillCI(t, s, repo, at)

	// Releases.
	rels := s.Releases()
	rid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	aid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	r := domain.Release{ID: rid, Repo: repo, Tag: "v1", Title: "v1", MakeLatest: true, TargetCommitish: "main", Author: "a", CreatedAt: at, PublishedAt: at, UpdatedAt: at, EverPublished: true}
	asset := domain.ReleaseAsset{ID: aid, ReleaseID: rid, Repo: repo, Name: "bin", ContentType: "application/octet-stream", Size: 1, State: domain.ReleaseAssetUploading, Uploader: "a", Charged: 1, CreatedAt: at, UpdatedAt: at}
	require.NoError(t, rels.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, SetLatest: true, LatestID: rid, Used: 1, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{asset}}))

	// CI settings.
	st := s.Settings()
	_, err = st.CreateEnvironment(ctx, repo, "prod", at)
	require.NoError(t, err)
	for _, sc := range []domain.SettingsScope{domain.RepoScope(repo), domain.EnvironmentScope(repo, "prod")} {
		_, err = st.PutSecret(ctx, sc, "S", []byte("x"), at)
		require.NoError(t, err)
		_, err = st.PutVariable(ctx, sc, "V", "v", at)
		require.NoError(t, err)
	}

	// Mirror, dependencies, languages, traffic.
	require.NoError(t, s.PutRepoConfig(ctx, domain.MirrorRepoConfig{Repo: repo, URL: "git@example.org:x", UpdatedAt: at}))
	require.NoError(t, s.PutStatus(ctx, domain.MirrorStatus{Repo: repo, State: domain.MirrorFailing, Class: domain.MirrorClassTransient, UpdatedAt: at}))
	require.NoError(t, s.PutSnapshot(ctx, repo, domain.MirrorSnapshot{URL: "git@example.org:x", At: at}))
	d := s.Deps()
	_, err = d.Mutate(ctx, repo, func(x *domain.RepoDeps) (bool, error) { x.Base().MR = 3; return true, nil })
	require.NoError(t, err)
	require.NoError(t, d.Ignore(ctx, repo, []domain.DepRef{{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}}))
	require.NoError(t, s.Languages().Put(ctx, domain.RepoLanguages{
		Repo: repo, RepoCreatedAt: at, Commit: oid("c"), Version: domain.LanguagesVersion, ComputedAt: at,
		Languages: []domain.LanguageBytes{{Name: "Go", Bytes: 1}},
	}))
	require.NoError(t, s.Traffic().Record(ctx, []domain.TrafficHit{{Repo: repo, Kind: domain.TrafficView, At: at.Add(time.Hour)}}))
}

// fillCI stores a run with a ready job and an active job holding a token, a check, a repository
// token, an action resolution, an annotation, concurrency groups, a ref tip, a
// disabled workflow and an artifact with a block.
func fillCI(t *testing.T, s *Store, repo domain.RepoName, at time.Time) {
	t.Helper()
	ctx := context.Background()
	ci := s.CI()
	const wf = ".github/workflows/ci.yml"
	sha := strings.Repeat("a", 40)
	d, err := ci.CreateRun(ctx, repo, wf, func(id, number int64) ports.CIRunDraft {
		j := domain.CIJob{
			ID: domain.NewJobID(id, 0, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build",
			Phase: domain.CIPhaseReady, ReadyAt: at, CreatedAt: at, Labels: []string{"self-hosted"}, TimeoutMinutes: 60, Planned: true,
			TokenHash: domain.HashTokenSecret("ermitejob_probe"),
		}
		ready := j // stays ready: the ciready/ index
		ready.ID, ready.Index, ready.TokenHash = domain.NewJobID(id, 1, 0), 1, domain.TokenHash{}
		return ports.CIRunDraft{
			Run: domain.CIRun{
				Repo: repo, ID: id, Number: number, Attempt: 1, WorkflowPath: wf, WorkflowName: "ci", Event: "push",
				Ref: "refs/heads/main", Sha: sha, Status: domain.CIQueued, CreatedAt: at,
			},
			Jobs:   []domain.CIJob{j, ready},
			Checks: []domain.CICheck{{ID: j.ID, Repo: repo, Sha: sha, Name: j.Name, Status: domain.CIQueued, RunID: id, JobID: j.ID, Attempt: 1, WorkflowName: "ci", CreatedAt: at}},
			Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
		}
	})
	require.NoError(t, err)
	j := d.Jobs[0]
	j.Phase = domain.CIPhaseRunning
	_, err = ci.Apply(ctx, ports.CIWrite{
		Jobs: []domain.CIJob{j},
		RepoTokens: []domain.CIRepoToken{{
			ID: "tok", Hash: domain.HashTokenSecret("ermitegh_probe"), Repo: repo, RunID: d.Run.ID, RunAttempt: 1, JobID: j.ID,
			ExpiresAt: at.Add(time.Hour), CreatedAt: at,
		}},
		Resolutions: []domain.CIActionResolution{{
			RunID: d.Run.ID, RunAttempt: 1, Key: "actions/checkout@v4", NameWithOwner: "actions/checkout",
			ResolvedSHA: strings.Repeat("1", 40), Source: domain.CIActionGitHub,
		}},
		Annotations: []ports.CIStepAnnotations{{
			Repo: repo, Exec: ports.CILogRef{RunID: d.Run.ID, JobID: j.ID, Attempt: 1}, Step: 1,
			Items: []domain.CIAnnotation{{Level: domain.AnnotationNotice, Message: "x", Step: 1}},
		}},
	})
	require.NoError(t, err)

	hold := func(st *domain.CIConcurrencyGroupState) error {
		e := domain.CIConcurrencyEntry{RunID: d.Run.ID, Attempt: 1}
		st.Record.Running = &e
		st.Marks = map[string]domain.CIConcurrencyMark{e.Key(): {Entry: e, Group: "g", State: domain.CIConcurrencyHolding}}
		return nil
	}
	require.NoError(t, ci.UpdateConcurrency(ctx, repo, "g", hold))
	require.NoError(t, ci.UpdateImplicitConcurrency(ctx, repo, "g", hold))
	require.NoError(t, ci.PutRefTip(ctx, domain.CIRefTip{Repo: repo, Ref: "refs/heads/main", Sha: sha, Actor: "a"}))
	require.NoError(t, ci.DisableWorkflow(ctx, repo, ".github/workflows/off.yml", at))

	art := domain.CIArtifact{
		ID: 1, Repo: repo, RunID: d.Run.ID, Attempt: 1, JobID: j.ID, Assignment: domain.HashTokenSecret("ermitejob_x"),
		Name: "dist", MediaType: domain.CIArtifactZip, State: domain.CIArtifactPending, CreatedAt: at, ExpiresAt: at.Add(time.Hour),
	}
	require.NoError(t, s.Artifacts().ApplyArtifacts(ctx, ports.CIArtifactWrite{
		Repo: repo, Used: 1, Put: []domain.CIArtifact{art},
		PutBlocks: []ports.CIArtifactBlock{{ArtifactID: art.ID, ID: []byte("a"), Size: 1, File: "61.00"}},
	}))
}
