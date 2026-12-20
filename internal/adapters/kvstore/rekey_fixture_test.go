// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

var rekeyCreated = time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)

// rekeyForeign names the repository whose job holds an archive token that
// reads the probe repository: that token is found only through ghtokenrepo/.
const rekeyForeign = "foreign"

// foreignReader is the run of rekeyForeign and the archive token its job holds.
type foreignReader struct {
	runID int64
	jobID string
	token domain.CIRepoToken
}

// fillForeignReader stores a run of the repository foreign, created here,
// whose job holds an archive token reading repo.
func fillForeignReader(t *testing.T, s *Store, repo domain.RepoName, foreignName string) foreignReader {
	t.Helper()
	ctx := context.Background()
	at := rekeyCreated
	foreign, err := domain.ParseRepoName(foreignName)
	require.NoError(t, err)
	require.NoError(t, s.Create(ctx, domain.Repo{ID: domain.NewRepoID(), Name: foreign, Visibility: domain.VisibilityPrivate, CreatedAt: at}))
	ci := s.CI()
	d, err := ci.CreateRun(ctx, foreign, ci.RepoIDForTest(t, foreign), ".github/workflows/ci.yml", func(id, number int64) ports.CIRunDraft {
		return ports.CIRunDraft{
			Run: domain.CIRun{
				Repo: foreign, ID: id, Number: number, Attempt: 1, WorkflowPath: ".github/workflows/ci.yml", WorkflowName: "ci",
				Event: "push", Ref: "refs/heads/main", Sha: strings.Repeat("b", 40), Status: domain.CIQueued, CreatedAt: at,
			},
			Jobs: []domain.CIJob{{
				ID: domain.NewJobID(id, 0, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: foreign, Key: "build", Name: "build",
				Phase: domain.CIPhaseReady, ReadyAt: at, CreatedAt: at, Labels: []string{"self-hosted"}, TimeoutMinutes: 60, Planned: true,
			}},
			Source: domain.CIRunSource{WorkflowYAML: "on: push", GithubJSON: "{}"},
		}
	})
	require.NoError(t, err)
	read, err := s.Get(ctx, repo)
	require.NoError(t, err)
	tok := domain.CIRepoToken{
		ID: "reader-" + foreignName, Hash: domain.HashTokenSecret("ermitegh_reader_" + foreignName), Repo: repo, RepoID: read.ID, RunID: d.Run.ID, RunAttempt: 1,
		JobID: d.Jobs[0].ID, Archive: true, Sha: strings.Repeat("1", 40), ExpiresAt: at.Add(time.Hour), CreatedAt: at,
	}
	_, err = ci.Apply(ctx, ports.CIWrite{RepoID: read.ID, RepoTokens: []domain.CIRepoToken{tok}})
	require.NoError(t, err)
	return foreignReader{runID: d.Run.ID, jobID: d.Jobs[0].ID, token: tok}
}

// readerTokenKeys are the keys of the archive token of fr.
func readerTokenKeys(fr foreignReader) []string {
	return []string{
		string(repoTokenKey(fr.token.ID)), string(repoTokenHashKey(fr.token.Hash)),
		string(repoTokenJobKey(fr.token)), string(repoTokenRepoKeyOf(fr.token)),
	}
}

// fillEveryFamily stores at least one record of every family of the Delete
// inventory for the repository, through the store's own writers, plus the
// archive token of a job of rekeyForeign that reads it, which it returns.
func fillEveryFamily(t *testing.T, s *Store, repo domain.RepoName) foreignReader {
	t.Helper()
	return fillEveryFamilyWith(t, s, repo, rekeyForeign)
}

// fillEveryFamilyWith is fillEveryFamily with the archive token held by a job
// of the repository foreign, which it creates: each repository of a store
// needs its own.
func fillEveryFamilyWith(t *testing.T, s *Store, repo domain.RepoName, foreign string) foreignReader {
	t.Helper()
	ctx := context.Background()
	at := rekeyCreated
	repoID := domain.NewRepoID()
	require.NoError(t, s.Create(ctx, domain.Repo{ID: repoID, Name: repo, Visibility: domain.VisibilityPublic, CreatedAt: at, Settings: domain.DefaultRepoSettings()}))
	require.NoError(t, s.Attachments().ReserveAttachment(ctx, domain.Attachment{ID: string(domain.NewRepoID()), RepoID: repoID, Name: "shot.png", Size: 1}, 1))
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
	mr, err := mrs.Create(ctx, repoID, domain.MergeRequest{Repo: repo, Title: title, Description: desc, Source: "feat/x", Target: "main", State: domain.MRStateOpen, Author: "a", CreatedAt: at, UpdatedAt: at})
	require.NoError(t, err)
	mr.CommentSeq = 1
	text, err := domain.ParsePlainText("note")
	require.NoError(t, err)
	require.NoError(t, mrs.SaveComment(ctx, repoID, mr, domain.Comment{ID: 1, Author: "a", Path: "a.txt", Line: 1, Side: domain.SideNew, CommitID: oid("d"), Text: text, CreatedAt: at}))
	require.NoError(t, mrs.SetRead(ctx, repo, repoID, mr.Number, oid("a")))
	require.NoError(t, mrs.PutMergeability(ctx, repoID, domain.Mergeability{Repo: repo, Number: mr.Number, State: domain.MergeabilityUpToDate, TargetID: oid("a"), HeadID: oid("b"), CheckedAt: at}))

	is := s.Issues()
	ititle, err := domain.ParseIssueTitle("i")
	require.NoError(t, err)
	body, err := domain.ParseIssueBody("b")
	require.NoError(t, err)
	issue, err := is.Create(ctx, repoID, domain.Issue{Repo: repo, Title: ititle, Body: body, State: domain.IssueStateOpen, Author: "a", CreatedAt: at, UpdatedAt: at})
	require.NoError(t, err)
	issue.CommentSeq = 1
	require.NoError(t, is.SaveComment(ctx, repoID, issue, domain.IssueComment{ID: 1, Author: "a", Text: body, CreatedAt: at}))
	_, _, err = s.IssueLinks().ReplaceLinks(ctx, repo, repoID, mr.Number, []int64{issue.Number}, []int64{issue.Number}, ports.ReferenceEvent{Actor: "a", At: at})
	require.NoError(t, err)
	pid, err := domain.NewPendingIssueID()
	require.NoError(t, err)
	require.NoError(t, s.PendingIssues().Put(ctx, repoID, domain.PendingIssue{ID: pid, Repo: repo, Title: ititle, Body: body, Author: "a", CreatedAt: at, IPHash: bytes.Repeat([]byte{7}, domain.IPHashLen)}))

	fillCI(t, s, repo, at)
	reader := fillForeignReader(t, s, repo, foreign)

	// Releases.
	rels := s.Releases()
	rid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	aid, err := rels.NextReleaseID(ctx)
	require.NoError(t, err)
	r := domain.Release{ID: rid, Repo: repo, Tag: "v1", Title: "v1", MakeLatest: true, TargetCommitish: "main", Author: "a", CreatedAt: at, PublishedAt: at, UpdatedAt: at, EverPublished: true}
	asset := domain.ReleaseAsset{ID: aid, ReleaseID: rid, RepoID: repoID, Repo: repo, Name: "bin", ContentType: "application/octet-stream", Size: 1, State: domain.ReleaseAssetUploading, Uploader: "a", Charged: 1, CreatedAt: at, UpdatedAt: at}
	require.NoError(t, rels.ApplyReleases(ctx, ports.ReleaseWrite{Repo: repo, RepoID: repoID, SetLatest: true, LatestID: rid, Used: 1, PutReleases: []domain.Release{r}, PutAssets: []domain.ReleaseAsset{asset}}))

	// CI settings.
	st := s.Settings()
	_, err = st.CreateEnvironment(ctx, repo, repoID, "prod", at)
	require.NoError(t, err)
	for _, sc := range []domain.SettingsScope{domain.RepoScope(repo), domain.EnvironmentScope(repo, "prod")} {
		_, err = st.PutSecret(ctx, sc, repoID, "S", []byte("x"), at)
		require.NoError(t, err)
		_, err = st.PutVariable(ctx, sc, repoID, "V", "v", at)
		require.NoError(t, err)
	}

	// Mirror, dependencies, languages, traffic.
	require.NoError(t, s.PutRepoConfig(ctx, repo, repoID, domain.MirrorRepoConfig{Repo: repo, URL: "git@example.org:x", UpdatedAt: at}))
	require.NoError(t, s.PutStatus(ctx, repo, repoID, domain.MirrorStatus{Repo: repo, State: domain.MirrorFailing, Class: domain.MirrorClassTransient, UpdatedAt: at}))
	require.NoError(t, s.PutSnapshot(ctx, repo, repoID, domain.MirrorSnapshot{URL: "git@example.org:x", At: at}))
	d := s.Deps()
	_, err = d.MutateForRepo(ctx, repo, repoID, func(x *domain.RepoDeps) (bool, error) { x.Base().MR = 3; return true, nil })
	require.NoError(t, err)
	require.NoError(t, d.IgnoreForRepo(ctx, repo, repoID, []domain.DepRef{{Ecosystem: domain.EcosystemGoMod, Name: "a/b", Version: "v1.0.0"}}))
	require.NoError(t, s.Languages().Put(ctx, repoID, domain.RepoLanguages{
		Repo: repo, RepoCreatedAt: at, Commit: oid("c"), Version: domain.LanguagesVersion, ComputedAt: at,
		Languages: []domain.LanguageBytes{{Name: "Go", Bytes: 1}},
	}))
	require.NoError(t, s.Traffic().Record(ctx, []domain.TrafficHit{{Repo: repo, Kind: domain.TrafficView, At: at.Add(time.Hour)}}))
	return reader
}

// fillCI stores a run with a ready job and an active job holding a token, a
// check, a repository token, an action resolution, an annotation, concurrency
// groups, a ref tip, a disabled workflow and an artifact with a block.
func fillCI(t *testing.T, s *Store, repo domain.RepoName, at time.Time) {
	t.Helper()
	ctx := context.Background()
	ci := s.CI()
	const wf = ".github/workflows/ci.yml"
	sha := strings.Repeat("a", 40)
	d, err := ci.CreateRun(ctx, repo, ci.RepoIDForTest(t, repo), wf, func(id, number int64) ports.CIRunDraft {
		j := domain.CIJob{
			ID: domain.NewJobID(id, 0, 0), RunID: id, Attempt: 1, RunAttempt: 1, Repo: repo, Key: "build", Name: "build",
			Phase: domain.CIPhaseReady, ReadyAt: at, CreatedAt: at, Labels: []string{"self-hosted"}, TimeoutMinutes: 60, Planned: true,
			TokenHash: domain.HashTokenSecret("ermitejob_" + repo.String()),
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
		RepoID: ci.RepoIDForTest(t, repo),
		Jobs:   []domain.CIJob{j},
		RepoTokens: []domain.CIRepoToken{{
			// The ID never holds the name: global keys name no repository.
			ID: domain.HashTokenSecret("id_" + repo.String()).String()[:16], Hash: domain.HashTokenSecret("ermitegh_" + repo.String()), Repo: repo, RunID: d.Run.ID, RunAttempt: 1, JobID: j.ID,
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
	require.NoError(t, ci.UpdateConcurrency(ctx, repo, ci.RepoIDForTest(t, repo), "g", hold))
	require.NoError(t, ci.UpdateImplicitConcurrency(ctx, repo, ci.RepoIDForTest(t, repo), "g", hold))
	require.NoError(t, ci.WriteRefTips(ctx, repo, scopeOfRepo(t, s, repo).id(), []domain.CIRefTip{{Repo: repo, RepoID: scopeOfRepo(t, s, repo).id(), Ref: "refs/heads/main", Sha: sha, Actor: "a"}}, nil))
	require.NoError(t, ci.DisableWorkflow(ctx, repo, scopeOfRepo(t, s, repo).id(), ".github/workflows/off.yml", at))

	aid, err := s.Artifacts().NextArtifactID(ctx)
	require.NoError(t, err)
	art := domain.CIArtifact{
		ID: aid, Repo: repo, RunID: d.Run.ID, Attempt: 1, JobID: j.ID, Assignment: domain.HashTokenSecret("ermitejob_x"),
		Name: "dist", MediaType: domain.CIArtifactZip, State: domain.CIArtifactPending, CreatedAt: at, ExpiresAt: at.Add(time.Hour),
	}
	require.NoError(t, s.Artifacts().ApplyArtifacts(ctx, ports.CIArtifactWrite{
		Repo: repo, RepoID: scopeOfRepo(t, s, repo).id(), Used: 1, Put: []domain.CIArtifact{art},
		PutBlocks: []ports.CIArtifactBlock{{ArtifactID: art.ID, ID: []byte("a"), Size: 1, File: "61.00"}},
	}))
}
