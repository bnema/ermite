// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase_test

import (
	"context"
	"errors"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// deleteNamed deletes the repository that name names now, pinned to its
// current ID; a missing one is not an error.
func deleteNamed(ctx context.Context, meta ports.RepoMetaStore, name domain.RepoName) error {
	repo, err := meta.Get(ctx, name)
	if errors.Is(err, domain.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return meta.Delete(ctx, name, repo.ID)
}

// mutateNamed is MutateForRepo on the repository that name names now.
func mutateNamed(ctx context.Context, meta ports.RepoMetaStore, name domain.RepoName, fn func(*domain.Repo) (bool, error)) (domain.Repo, error) {
	repo, err := meta.Get(ctx, name)
	if err != nil {
		return domain.Repo{}, err
	}
	return meta.MutateForRepo(ctx, name, repo.ID, fn)
}
