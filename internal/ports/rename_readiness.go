// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"context"
	"time"

	"bnema.dev/ermite/internal/domain"
)

// RenameReadiness tells whether the one-time startup passes a rename depends
// on completed: until the CI secrets are bound to repository IDs, a rename
// would leave the name-sealed ones unreadable; until the journal entries carry
// the repository ID, a rename would leave the older ones to whichever
// repository takes the name. *kvstore.Store implements it.
type RenameReadiness interface {
	// SecretsBoundToID reports that the startup re-seal pass completed.
	SecretsBoundToID(ctx context.Context) (bool, error)
	// JournalIDsFilled reports that the startup pass that fills in the
	// repository ID of the older journal entries completed.
	JournalIDsFilled(ctx context.Context) (bool, error)
}

// JournalIDFillStore fills in, once at startup and before serving, the
// repository ID of the journal entries written before the entries recorded
// it. *kvstore.Journal implements it.
type JournalIDFillStore interface {
	// JournalIDsFilled reports that the pass completed.
	JournalIDsFilled(ctx context.Context) (bool, error)
	// FillRepoIDs gives each entry without a repository ID the ID resolve
	// returns for the name it was written under and its time; an empty ID
	// leaves the entry as it is. It writes in bounded batches, each durable
	// on its own: a pass interrupted and run again skips the entries already
	// filled. It returns how many entries it filled.
	FillRepoIDs(ctx context.Context, resolve func(name domain.RepoName, at time.Time) domain.RepoID) (int, error)
	// MarkJournalIDsFilled records that the pass completed.
	MarkJournalIDsFilled(ctx context.Context) error
}
