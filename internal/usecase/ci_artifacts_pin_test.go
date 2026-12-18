// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// pinAuthorized is the ID of the repository the artifact calls are authorized
// on; pinReplace the one that takes its name.
const (
	pinAuthorized domain.RepoID = "rid"
	pinReplace    domain.RepoID = "new"
)

// pinFixture runs an artifact path against mocks whose ApplyArtifacts behaves
// like the store: a write bound to another ID than the repository the name
// currently names is domain.ErrNotFound. replace says when the repository is
// replaced: "never", "before" the first write, or "between" the first
// attempt (which then fails on a conflict) and the retry.
type pinFixture struct {
	c       *CI
	secret  string
	job     domain.CIJob
	repo    domain.RepoName
	arts    *mocks.CIArtifactStore
	store   *mocks.CIStore
	meta    *mocks.RepoMetaStore
	blobs   *mocks.BlobStore
	current domain.RepoID
	writes  []domain.RepoID
}

var pinNow = time.Unix(1000, 0).UTC()

func newPinFixture(t *testing.T, replace string) *pinFixture {
	t.Helper()
	repo, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	secret := domain.JobTokenPrefix + strings.Repeat("b", domain.CITokenRandomLen)
	hash := domain.HashTokenSecret(secret)
	j := domain.CIJob{ID: "1-0-0", RunID: 1, RunAttempt: 1, Repo: repo, TokenHash: hash, Phase: domain.CIPhaseRunning}
	f := &pinFixture{secret: secret, job: j, repo: repo, current: pinAuthorized}
	if replace == "before" {
		f.current = pinReplace
	}

	f.store = mocks.NewCIStore(t)
	f.store.EXPECT().FindJobByToken(mock.Anything, hash, mock.Anything).Return(j, nil).Maybe()
	f.store.EXPECT().GetJob(mock.Anything, j.RunID, j.RunAttempt, j.ID).Return(j, nil).Maybe()
	f.store.EXPECT().GetRunSource(mock.Anything, j.RunID).Return(domain.CIRunSource{RunID: j.RunID, Repo: repo, RepoID: pinAuthorized}, nil).Maybe()
	f.store.EXPECT().GetRun(mock.Anything, pinAuthorized, j.RunID).Return(domain.CIRun{ID: j.RunID, Repo: repo, Ref: "refs/heads/main"}, nil).Maybe()
	f.meta = mocks.NewRepoMetaStore(t)
	f.meta.EXPECT().Get(mock.Anything, repo).Return(domain.Repo{ID: pinAuthorized, Name: repo, Visibility: domain.VisibilityPrivate}, nil).Maybe()

	f.arts = mocks.NewCIArtifactStore(t)
	f.arts.EXPECT().ArtifactUsage(mock.Anything, pinAuthorized).Return(0, 1, nil).Maybe()
	f.arts.EXPECT().NextArtifactID(mock.Anything).Return(9, nil).Maybe()
	f.arts.EXPECT().BlockArtifactIDs(mock.Anything).Return(nil, nil).Maybe()
	f.arts.EXPECT().ApplyArtifacts(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, w ports.CIArtifactWrite) error {
		f.writes = append(f.writes, w.RepoID)
		if replace == "between" && len(f.writes) == 1 {
			f.current = pinReplace // replaced after the first attempt was staged
			return domain.ErrConflict
		}
		if w.RepoID != f.current {
			return domain.ErrNotFound
		}
		return nil
	}).Maybe()
	clock := mocks.NewClock(t)
	clock.EXPECT().Now().Return(pinNow).Maybe()
	f.blobs, _, _ = artifactBlobMock(t, false)
	f.c = &CI{cfg: CIConfig{
		Store: f.store, Meta: f.meta, Artifacts: f.arts, Blobs: f.blobs, Clock: clock,
		ArtifactLimits: ports.ArtifactLimits{Quota: 1 << 30, MaxSize: 1 << 30, Retention: time.Hour},
	}}
	return f
}

// artifact is an artifact of the job, stored under the authorized repository.
func (f *pinFixture) artifact(state domain.CIArtifactState) domain.CIArtifact {
	return domain.CIArtifact{
		ID: 7, Repo: f.repo, RepoID: pinAuthorized, RunID: f.job.RunID, Attempt: 1, JobID: f.job.ID, Assignment: f.job.TokenHash,
		Name: "dist", State: state, Store: domain.CIArtifactStoreBlob, Version: 3,
		CreatedAt: pinNow.Add(-time.Minute), ExpiresAt: pinNow.Add(time.Hour),
	}
}

func (f *pinFixture) has(a domain.CIArtifact) {
	f.arts.EXPECT().GetArtifact(mock.Anything, a.ID).Return(a, nil).Maybe()
	f.arts.EXPECT().RunArtifacts(mock.Anything, pinAuthorized, a.RunID).Return([]domain.CIArtifact{a}, nil).Maybe()
}

// pinPaths are the artifact writes; each returns the error of the call, nil
// for those that log it.
var pinPaths = map[string]func(t *testing.T, f *pinFixture) error{
	"create": func(t *testing.T, f *pinFixture) error {
		f.arts.EXPECT().RunArtifacts(mock.Anything, pinAuthorized, f.job.RunID).Return(nil, nil).Maybe()
		_, err := f.c.CreateJobArtifact(t.Context(), f.secret, ports.CreateJobArtifactParams{JobID: f.job.ID, Name: "dist"})
		return err
	},
	"upload": func(t *testing.T, f *pinFixture) error {
		f.has(f.artifact(domain.CIArtifactPending))
		f.arts.EXPECT().ArtifactBlocks(mock.Anything, int64(7)).Return(nil, nil).Maybe()
		_, err := f.c.UploadJobArtifactBlock(t.Context(), f.secret, f.job.ID, 7, []byte("blk"), strings.NewReader("data"))
		return err
	},
	"commit": func(t *testing.T, f *pinFixture) error {
		a := f.artifact(domain.CIArtifactPending)
		a.Charged = 4
		f.has(a)
		_, err := f.blobs.Put(t.Context(), a.BlockKey("f"), strings.NewReader("data"), 4)
		require.NoError(t, err)
		f.arts.EXPECT().ArtifactBlocks(mock.Anything, a.ID).Return([]ports.CIArtifactBlock{{ArtifactID: a.ID, ID: []byte("blk"), Size: 4, File: "f"}}, nil).Maybe()
		_, _, err = f.c.CommitJobArtifact(t.Context(), f.secret, f.job.ID, a.ID, [][]byte{[]byte("blk")})
		return err
	},
	"finalize": func(t *testing.T, f *pinFixture) error {
		f.has(f.artifact(domain.CIArtifactCommitted))
		_, err := f.c.FinalizeJobArtifact(t.Context(), f.secret, f.job.ID, "dist", 0, "")
		return err
	},
	"job delete": func(t *testing.T, f *pinFixture) error {
		f.has(f.artifact(domain.CIArtifactFinal))
		_, err := f.c.DeleteJobArtifact(t.Context(), f.secret, f.job.ID, "dist")
		return err
	},
	"job ended": func(t *testing.T, f *pinFixture) error {
		f.has(f.artifact(domain.CIArtifactPending))
		j := f.job
		j.Phase = domain.CIPhaseEnded
		f.c.artifactsJobEnded(t.Context(), j)
		return nil
	},
	"owner delete": func(t *testing.T, f *pinFixture) error {
		f.has(f.artifact(domain.CIArtifactFinal))
		return f.c.DeleteArtifact(t.Context(), domain.Root(), f.repo, 7)
	},
	"sweep": func(t *testing.T, f *pinFixture) error {
		a := f.artifact(domain.CIArtifactFinal)
		a.ExpiresAt = pinNow.Add(-time.Minute)
		f.has(a)
		f.arts.EXPECT().AllArtifacts(mock.Anything).Return([]domain.CIArtifact{a}, nil)
		f.c.sweepArtifacts(t.Context())
		return nil
	},
}

// Every artifact write is bound to the repository it was authorized on, on
// every attempt: a repository replaced under the name before the first write
// or between two attempts makes the write domain.ErrNotFound, and no attempt
// names the repository that took the name.
func TestArtifactWritesArePinnedToTheAuthorizedRepository(t *testing.T) {
	for path, run := range pinPaths {
		for _, replace := range []string{"never", "before", "between"} {
			t.Run(path+"/"+replace, func(t *testing.T) {
				f := newPinFixture(t, replace)
				err := run(t, f)
				require.NotEmpty(t, f.writes, "the path writes")
				for _, id := range f.writes {
					assert.Equal(t, pinAuthorized, id, "every attempt is bound to the authorized repository")
				}
				switch replace {
				case "never":
					require.NoError(t, err)
					assert.Len(t, f.writes, 1)
				case "before":
					if err != nil || (path != "job ended" && path != "sweep") {
						require.ErrorIs(t, err, domain.ErrNotFound)
					}
					assert.Len(t, f.writes, 1)
				case "between":
					if err != nil || (path != "job ended" && path != "sweep") {
						require.ErrorIs(t, err, domain.ErrNotFound)
					}
					assert.Len(t, f.writes, 2, "retried once, then refused")
				}
			})
		}
	}
}

// A job whose run is bound to no repository any more (gone with it) writes
// nothing: its artifact calls are domain.ErrNotFound.
func TestArtifactJobWithoutRunSourceWritesNothing(t *testing.T) {
	f := newPinFixture(t, "never")
	f.store = mocks.NewCIStore(t)
	f.store.EXPECT().FindJobByToken(mock.Anything, f.job.TokenHash, mock.Anything).Return(f.job, nil)
	f.store.EXPECT().GetRunSource(mock.Anything, f.job.RunID).Return(domain.CIRunSource{}, domain.ErrNotFound)
	f.c.cfg.Store = f.store
	_, err := f.c.CreateJobArtifact(t.Context(), f.secret, ports.CreateJobArtifactParams{JobID: f.job.ID, Name: "dist"})
	require.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, f.writes)
}
