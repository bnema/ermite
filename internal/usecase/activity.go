// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// recordActivity is best-effort: a metadata failure never fails the action.
// repo is the repository the action was authorized on: the write is pinned to
// its ID (see touchActiveAt).
func recordActivity(ctx context.Context, meta ports.RepoMetaStore, repo domain.Repo, at time.Time) {
	if _, err := touchActiveAt(ctx, meta, repo, at); err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("repo", repo.Name.String()).Msg("record repository activity")
	}
}

// touchActiveAt preserves later activity and retries concurrent metadata writes,
// on the repository of target.ID only. A repository deleted meanwhile, or
// deleted and created again under its name, is not an error and is not touched.
func touchActiveAt(ctx context.Context, meta ports.RepoMetaStore, target domain.Repo, now time.Time) (domain.Repo, error) {
	name := target.Name
	repo, err := meta.MutateForRepo(ctx, name, target.ID, func(repo *domain.Repo) (bool, error) {
		changed := false
		if now.After(repo.ActiveAt) {
			repo.ActiveAt = now
			changed = true
		}
		return changed, nil
	})
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Repo{}, nil
	}
	if err != nil {
		return repo, fmt.Errorf("update repository %q: %w", name, err)
	}
	return repo, nil
}
