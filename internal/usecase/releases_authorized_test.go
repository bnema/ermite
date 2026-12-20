// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// The repository authorized for a release write is read by its ID and must
// still be named as authorized: an ID now under another name is the plain
// domain.ErrNotFound of a missing repository, and a failed read names the ID.
func TestReleasesAuthorizedRepo(t *testing.T) {
	ctx := context.Background()
	name, err := domain.ParseRepoName("proj")
	require.NoError(t, err)
	other, err := domain.ParseRepoName("renamed")
	require.NoError(t, err)
	id := domain.RepoID("proj-id")
	meta := mocks.NewRepoMetaStore(t)
	r := NewReleases(nil, nil, meta, nil, nil, nil, nil, nil, ports.ReleaseLimits{})

	meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: other}, nil).Once()
	_, err = r.authorizedRepo(ctx, name, id)
	assert.Equal(t, domain.ErrNotFound, err, "another name answers like a missing repository")

	meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{}, domain.ErrNotFound).Once()
	_, err = r.authorizedRepo(ctx, name, id)
	assert.Equal(t, domain.ErrNotFound, err)

	meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{}, domain.ErrUnavailable).Once()
	_, err = r.authorizedRepo(ctx, name, id)
	require.ErrorIs(t, err, domain.ErrUnavailable)
	assert.Contains(t, err.Error(), "get repository proj-id")

	meta.EXPECT().GetByID(mock.Anything, id).Return(domain.Repo{ID: id, Name: name}, nil).Once()
	got, err := r.authorizedRepo(ctx, name, id)
	require.NoError(t, err)
	assert.Equal(t, id, got.ID)
}
