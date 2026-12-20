// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// A local "uses: ./..." is read in the repository of the run, by its ID, even
// when the name now names another repository; a call from a file of another
// repository of the server looks that repository up by name.
func TestLocalReusableWorkflowIsReadInTheRunsRepository(t *testing.T) {
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	other, err := domain.ParseRepoName("lib")
	require.NoError(t, err)
	const runID, replacement, otherID = domain.RepoID("id-run"), domain.RepoID("id-replacement"), domain.RepoID("id-lib")
	sha := strings.Repeat("a", 40)
	commit, err := domain.ParseObjectID(sha)
	require.NoError(t, err)
	rev := domain.RevisionOf(commit)
	tp, err := domain.ParseTreePath(".github/workflows/called.yml")
	require.NoError(t, err)
	ref := callRef{local: true, path: tp.String()}
	rs := &runState{run: domain.CIRun{Repo: name, Sha: sha}, src: &domain.CIRunSource{RepoID: runID}}
	yaml := "on: workflow_call\n"
	blob := func(id domain.RepoID, r *mocks.RepoReader) {
		r.EXPECT().OpenBlob(mock.Anything, id, rev, tp).Return(domain.BlobInfo{Size: int64(len(yaml))}, io.NopCloser(strings.NewReader(yaml)), nil).Once()
	}
	for _, tc := range []struct {
		name string
		home *domain.CICall
		want domain.RepoID
	}{
		{name: "the run's workflow", want: runID},
		{name: "a file of the run's repository", home: &domain.CICall{Repository: name.String(), Sha: sha}, want: runID},
		{name: "a file of another repository", home: &domain.CICall{Repository: other.String(), Sha: sha}, want: otherID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta, reader := mocks.NewRepoMetaStore(t), mocks.NewRepoReader(t)
			// The name of the run now names a replacement: never read.
			meta.EXPECT().Get(mock.Anything, name).Return(domain.Repo{ID: replacement, Name: name}, nil).Maybe()
			meta.EXPECT().Get(mock.Anything, other).Return(domain.Repo{ID: otherID, Name: other}, nil).Maybe()
			blob(tc.want, reader)
			c := &CI{cfg: CIConfig{Meta: meta, Reader: reader}}
			f, err := c.loadCallee(t.Context(), rs, tc.home, domain.CIJob{}, ref)
			require.NoError(t, err)
			require.Equal(t, yaml, string(f.yaml))
		})
	}
}

// A local "uses: ./..." in a file of another repository of the server is read
// in that repository by the ID the call resolved, never by its name: once the
// repository is deleted and another is created under the name, the file is
// not found (issue #178).
func TestLocalReusableWorkflowIsReadByTheCallsRepoID(t *testing.T) {
	run, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	lib, err := domain.ParseRepoName("lib")
	require.NoError(t, err)
	const libID, replacement = domain.RepoID("id-lib"), domain.RepoID("id-lib-again")
	sha := strings.Repeat("b", 40)
	commit, err := domain.ParseObjectID(sha)
	require.NoError(t, err)
	tp, err := domain.ParseTreePath(".github/workflows/inner.yml")
	require.NoError(t, err)
	rs := &runState{run: domain.CIRun{Repo: run, Sha: strings.Repeat("a", 40)}, src: &domain.CIRunSource{RepoID: "id-run"}}
	home := &domain.CICall{Repository: lib.String(), RepoID: libID, Sha: sha}
	ref := callRef{local: true, path: tp.String()}
	yaml := "on: workflow_call\n"

	t.Run("the repository of the call", func(t *testing.T) {
		meta, reader := mocks.NewRepoMetaStore(t), mocks.NewRepoReader(t)
		reader.EXPECT().OpenBlob(mock.Anything, libID, domain.RevisionOf(commit), tp).
			Return(domain.BlobInfo{Size: int64(len(yaml))}, io.NopCloser(strings.NewReader(yaml)), nil).Once()
		c := &CI{cfg: CIConfig{Meta: meta, Reader: reader}}
		f, err := c.loadCallee(t.Context(), rs, home, domain.CIJob{}, ref)
		require.NoError(t, err)
		require.Equal(t, yaml, string(f.yaml))
		require.Equal(t, libID, f.repoID, "kept for the calls of this file")
	})

	t.Run("deleted, and the name taken again", func(t *testing.T) {
		meta, reader := mocks.NewRepoMetaStore(t), mocks.NewRepoReader(t)
		// The name now names the replacement: it is never asked for or read.
		meta.EXPECT().Get(mock.Anything, lib).Return(domain.Repo{ID: replacement, Name: lib}, nil).Maybe()
		reader.EXPECT().OpenBlob(mock.Anything, libID, domain.RevisionOf(commit), tp).
			Return(domain.BlobInfo{}, nil, domain.ErrNotFound).Once()
		c := &CI{cfg: CIConfig{Meta: meta, Reader: reader}}
		_, err := c.loadCallee(t.Context(), rs, home, domain.CIJob{}, ref)
		text, ok := isCallFailure(err)
		require.True(t, ok, "%v", err)
		require.Equal(t, "Unable to find reusable workflow '"+tp.String()+"' in 'lib' at '"+sha+"'", text)
	})

	t.Run("a call stored without its repository ID", func(t *testing.T) {
		meta, reader := mocks.NewRepoMetaStore(t), mocks.NewRepoReader(t)
		meta.EXPECT().Get(mock.Anything, lib).Return(domain.Repo{ID: libID, Name: lib}, nil).Once()
		reader.EXPECT().OpenBlob(mock.Anything, libID, domain.RevisionOf(commit), tp).
			Return(domain.BlobInfo{Size: int64(len(yaml))}, io.NopCloser(strings.NewReader(yaml)), nil).Once()
		c := &CI{cfg: CIConfig{Meta: meta, Reader: reader}}
		old := &domain.CICall{Repository: lib.String(), Sha: sha}
		f, err := c.loadCallee(t.Context(), rs, old, domain.CIJob{}, ref)
		require.NoError(t, err)
		require.Equal(t, yaml, string(f.yaml))
		require.Equal(t, libID, f.repoID, "the ID the name found is kept for the call planned from the file")
	})
}
