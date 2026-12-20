// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"fmt"
	"time"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// fillJournalRepoIDs runs before serving and before any rename can happen
// (Repos.Update refuses renames until it completed): each journal entry
// written before the entries recorded the repository ID gets the ID of the
// live repository of its name, when that repository existed at the time of
// the entry. An entry of a repository deleted, or created again since, keeps
// no ID and belongs to no repository. The marker is written last; a pass
// interrupted before it starts over and skips the entries already filled.
func fillJournalRepoIDs(ctx context.Context, store ports.JournalIDFillStore, meta ports.RepoMetaStore) error {
	done, err := store.JournalIDsFilled(ctx)
	if err != nil || done {
		return err
	}
	all, err := meta.List(ctx)
	if err != nil {
		return fmt.Errorf("list repositories: %w", err)
	}
	byName := make(map[domain.RepoName]domain.Repo, len(all))
	for _, r := range all {
		byName[r.Name] = r
	}
	n, err := store.FillRepoIDs(ctx, func(name domain.RepoName, at time.Time) domain.RepoID {
		if r, ok := byName[name]; ok && !r.CreatedAt.After(at) {
			return r.ID
		}
		return ""
	})
	if err != nil {
		return err
	}
	if n > 0 {
		log := zerowrap.FromCtx(ctx)
		log.Info().Int("entries", n).Msg("journal entries bound to repository IDs")
	}
	return store.MarkJournalIDsFilled(ctx)
}
