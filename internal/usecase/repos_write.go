// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// MaxDescriptionLen is the longest repository description, in bytes.
const MaxDescriptionLen = 500

// validateDescription accepts a one-line description of valid UTF-8.
func validateDescription(s string) error {
	if len(s) > MaxDescriptionLen {
		return fmt.Errorf("%w: description is longer than %d bytes", domain.ErrInvalid, MaxDescriptionLen)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: description is not valid UTF-8", domain.ErrInvalid)
	}
	for _, c := range s {
		if unicode.IsControl(c) {
			return fmt.Errorf("%w: description must be one line without control characters", domain.ErrInvalid)
		}
	}
	return nil
}

// View adds the default branch to a repository the caller has already been
// allowed to see. A repository without a directory has no default branch.
func (r *Repos) View(ctx context.Context, repo domain.Repo) (ports.RepoView, error) {
	branch, err := r.git.HeadBranch(ctx, repo.Name)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return ports.RepoView{}, fmt.Errorf("read default branch of %q: %w", repo.Name, err)
	}
	view := ports.RepoView{Repo: repo, DefaultBranch: branch}
	if r.langStore != nil {
		// Best effort: a failure or a count of another repository of that name
		// leaves the languages out.
		rec, ok, err := r.langStore.Get(ctx, repo.Name)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				ctxLog(ctx).Warn().Err(err).Str("repo", repo.Name.String()).Msg("read the languages")
			}
		case ok && rec.RepoCreatedAt.Equal(repo.CreatedAt):
			view.Languages = rec.Shares()
			view.LanguagesTruncated = rec.Truncated
		}
	}
	return view, nil
}

// Update changes the description, the topics, the visibility, the default branch and the
// merge settings and archived state of a repository, and publishes RepoUpdated. The principal needs repo:admin on it
// (see adminAccess for what the others learn) and no branch prefixes. At least one field must be set,
// else domain.ErrInvalid. A default branch that does not exist gives
// domain.ErrPreconditionFailed; nothing is written before every check passed.
// The metadata is written first, then HEAD, and RepoUpdated is published after
// both. When only the HEAD move fails, RepoUpdated is still published for the
// stored metadata and the HEAD error is returned.
func (r *Repos) Update(ctx context.Context, p domain.Principal, name domain.RepoName, params ports.UpdateRepoParams) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, r.meta, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if err := adminAccess(p, repo); err != nil {
		return domain.Repo{}, err
	}
	if repo.Archived && (params.Archived == nil || *params.Archived) {
		return domain.Repo{}, domain.ErrArchived
	}
	before := repo
	if params.Description == nil && params.Topics == nil && params.Visibility == nil && params.DefaultBranch == nil &&
		params.AllowedMergeModes == nil && params.AllowAutoMerge == nil && params.CIAutoCancel == nil && params.Issues == nil && params.Archived == nil {
		return domain.Repo{}, fmt.Errorf("%w: nothing to update", domain.ErrInvalid)
	}
	if params.AllowedMergeModes != nil {
		modes, err := domain.NormalizeMergeModes(*params.AllowedMergeModes)
		if err != nil {
			return domain.Repo{}, err
		}
		params.AllowedMergeModes = &modes
	}
	if params.Issues != nil {
		mode, err := domain.ParseIssuesMode(params.Issues.String())
		if err != nil {
			return domain.Repo{}, err
		}
		params.Issues = &mode
	}
	if params.Description != nil {
		if err := validateDescription(*params.Description); err != nil {
			return domain.Repo{}, err
		}
	}
	if params.Topics != nil {
		topics, err := domain.NormalizeTopics(*params.Topics)
		if err != nil {
			return domain.Repo{}, err
		}
		params.Topics = &topics
	}
	if params.Visibility != nil {
		if _, err := domain.ParseVisibility(params.Visibility.String()); err != nil {
			return domain.Repo{}, err
		}
	}
	if params.DefaultBranch != nil {
		if *params.DefaultBranch == "" {
			return domain.Repo{}, fmt.Errorf("%w: default branch is empty", domain.ErrInvalid)
		}
		ok, err := r.git.HasBranch(ctx, name, *params.DefaultBranch)
		if err != nil {
			return domain.Repo{}, fmt.Errorf("check branch %q of %q: %w", *params.DefaultBranch, name, err)
		}
		if !ok {
			return domain.Repo{}, fmt.Errorf("%w: branch %q does not exist", domain.ErrPreconditionFailed, *params.DefaultBranch)
		}
	}

	// Metadata first, then HEAD. The two writes are not atomic: when moving
	// HEAD fails after the metadata was stored, the stored change is still
	// published as RepoUpdated (a repository made private must be withdrawn
	// from the watchers) and the call then fails with the HEAD error. The
	// branch was checked above, so the remaining causes are a vanished
	// repository or an I/O failure.
	metaDone := false
	if params.Description != nil || params.Topics != nil || params.Visibility != nil || params.AllowedMergeModes != nil || params.AllowAutoMerge != nil || params.CIAutoCancel != nil || params.Issues != nil || params.Archived != nil {
		update := func() error {
			repo, err = r.updateMeta(ctx, name, repo.ID, params)
			return err
		}
		// Archiving takes the merge lock too, so that a merge which read the
		// repository as writable cannot move a branch once it is archived.
		if r.mergeGate != nil && (params.AllowedMergeModes != nil || params.AllowAutoMerge != nil || params.Archived != nil) {
			err = r.mergeGate.WithMergeLock(ctx, before.ID, update)
		} else {
			err = update()
		}
		if err != nil {
			return domain.Repo{}, err
		}
		metaDone = true
		if r.autoMerge != nil {
			r.autoMerge.OnRepoChanged(ctx, before.ID)
		}
	}
	var headErr error
	if params.DefaultBranch != nil {
		if err := r.git.SetDefaultBranch(ctx, name, *params.DefaultBranch); err != nil {
			headErr = fmt.Errorf("set default branch of %q: %w", name, err)
			if !metaDone {
				return domain.Repo{}, headErr
			}
		} else if r.mirror != nil {
			// The default branch decides which refs are mirrored.
			r.mirror.OnPush(ctx, name, []domain.RefUpdate{{Ref: "HEAD"}})
		}
		if headErr == nil && r.langs != nil {
			r.langs.OnRepoChanged(ctx, name) // the count follows the default branch
		}
	}

	log := zerowrap.FromCtx(ctx)
	log.Info().
		Str("repo", name.String()).
		Bool("description", params.Description != nil).
		Bool("topics", params.Topics != nil).
		Bool("visibility", params.Visibility != nil).
		Bool("default_branch", params.DefaultBranch != nil).
		Bool("settings", params.AllowedMergeModes != nil || params.AllowAutoMerge != nil || params.CIAutoCancel != nil || params.Issues != nil).
		Str("principal", p.Label()).Str("token_id", p.TokenID()).
		Msg("repository updated")
	r.bus.Publish(ctx, domain.RepoUpdated{
		Repo: name, At: r.clock.Now().UTC(),
		RepoID: repo.ID, Visibility: repo.Visibility, Previous: before.Visibility, CreatedAt: repo.CreatedAt,
	})
	if headErr != nil {
		return domain.Repo{}, headErr
	}
	return repo, nil
}

// updateMeta applies the metadata fields to the repository of ID id, the one
// authorized, retrying when a write (a push recording pushed_at) gets in
// between. One created again under the name meanwhile is domain.ErrNotFound.
func (r *Repos) updateMeta(ctx context.Context, name domain.RepoName, id domain.RepoID, params ports.UpdateRepoParams) (domain.Repo, error) {
	repo, err := r.meta.MutateForRepo(ctx, name, id, func(repo *domain.Repo) (bool, error) {
		if repo.Archived && (params.Archived == nil || *params.Archived) {
			return false, domain.ErrArchived
		}
		if params.Archived != nil {
			repo.Archived = *params.Archived
		}
		if params.Description != nil {
			repo.Description = *params.Description
		}
		if params.Topics != nil {
			repo.Topics = *params.Topics
		}
		if params.Visibility != nil {
			repo.Visibility = *params.Visibility
		}
		repo.Settings = repo.EffectiveSettings()
		if params.AllowedMergeModes != nil {
			repo.Settings.AllowedMergeModes = *params.AllowedMergeModes
		}
		if params.AllowAutoMerge != nil {
			repo.Settings.AllowAutoMerge = *params.AllowAutoMerge
		}
		if params.CIAutoCancel != nil {
			repo.Settings.CIAutoCancelDisabled = !*params.CIAutoCancel
		}
		if params.Issues != nil {
			repo.Settings.Issues = *params.Issues
		}
		return true, nil
	})
	if err != nil {
		return domain.Repo{}, fmt.Errorf("update repository %q: %w", name, err)
	}
	return repo, nil
}

// Delete moves the repository directory to the trash, removes its metadata
// and publishes RepoDeleted. The principal needs repo:admin on it (see
// adminAccess) and no branch prefixes. A repository whose directory is already gone, left by a
// delete that failed half way, loses its metadata.
//
// Every step is pinned to the repository authorized: one deleted and created
// again under the name before its directory is trashed, or before its
// metadata is deleted, is domain.ErrNotFound, and none of the replacement's
// data (CI logs, release and attachment blobs) is removed and no RepoDeleted
// is published. The Git directory is named by the repository name only: a
// replacement created between the last check of the ID and the move to the
// trash can still lose its directory (the Git side is not pinned yet).
func (r *Repos) Delete(ctx context.Context, p domain.Principal, name domain.RepoName) error {
	repo, err := lookupRepo(ctx, r.meta, name)
	if err != nil {
		return err
	}
	if err := adminAccess(p, repo); err != nil {
		return err
	}
	if err := r.stillNamed(ctx, repo); err != nil {
		return err
	}
	log := zerowrap.FromCtx(ctx)
	switch err := r.git.Trash(ctx, name); {
	case errors.Is(err, domain.ErrNotFound):
		log.Warn().Str("repo", name.String()).Msg("repository directory already gone, removing its metadata")
	case err != nil:
		return fmt.Errorf("trash repository %q: %w", name, err)
	}
	// Listed before the records go, since the logs are found by run id and
	// the blobs by asset; acted on only once the metadata of repo.ID is gone.
	runIDs, assets := r.repoContents(ctx, name)
	if err := r.meta.Delete(ctx, name, repo.ID); err != nil {
		return fmt.Errorf("delete metadata of %q: %w", name, err)
	}
	r.removeRepoContents(context.WithoutCancel(ctx), repo, runIDs, assets)
	log.Info().Str("repo", name.String()).Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("repository deleted")
	r.bus.Publish(ctx, domain.RepoDeleted{Repo: name, RepoID: repo.ID, Visibility: repo.Visibility, At: r.clock.Now().UTC(), CreatedAt: repo.CreatedAt})
	return nil
}

// stillNamed is domain.ErrNotFound when the name of repo no longer names the
// repository of its ID: deleted, or deleted and created again.
func (r *Repos) stillNamed(ctx context.Context, repo domain.Repo) error {
	cur, err := r.meta.Get(ctx, repo.Name)
	if err != nil {
		return err
	}
	if cur.ID != repo.ID {
		return domain.ErrNotFound
	}
	return nil
}

// repoContents lists the CI runs and the release assets of the repository
// named name; a listing that fails is logged and left to the sweeps.
func (r *Repos) repoContents(ctx context.Context, name domain.RepoName) ([]int64, []domain.ReleaseAsset) {
	log := zerowrap.FromCtx(ctx)
	var runIDs []int64
	if r.ci != nil {
		if ids, err := r.ci.RunIDs(ctx, name); err == nil {
			runIDs = ids
		} else {
			log.Warn().Err(err).Str("repo", name.String()).Msg("list the CI runs of the repository; their logs are left to the sweep")
		}
	}
	var assets []domain.ReleaseAsset
	if r.releases != nil {
		var err error
		assets, err = r.releases.AssetsOf(ctx, name)
		if err != nil {
			log.Warn().Err(err).Str("repo", name.String()).Msg("list release assets; orphan sweep will remove their blobs")
		}
	}
	return runIDs, assets
}

// removeRepoContents removes what the deleted repository kept outside its
// metadata: release and attachment blobs, CI logs and CI memory.
func (r *Repos) removeRepoContents(ctx context.Context, repo domain.Repo, runIDs []int64, assets []domain.ReleaseAsset) {
	if r.releases != nil {
		r.releases.OnRepoDeleted(ctx, repo.Name, assets)
	}
	r.removeRepoAttachmentBlobs(ctx, repo.ID)
	if r.ci == nil {
		return
	}
	r.ci.ForgetRepo(repo.Name)
	if len(runIDs) > 0 {
		if err := r.ci.RemoveLogs(ctx, runIDs); err != nil {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Err(err).Str("repo", repo.Name.String()).Msg("remove the CI logs of the repository; the sweep will")
		}
	}
}

// Like release asset cleanup, this runs after metadata deletion. Listing by
// immutable ID includes blobs published between authorization and the fence.
// An upload that finishes writing after this listing cannot publish and must
// remove its own blob.
func (r *Repos) removeRepoAttachmentBlobs(ctx context.Context, id domain.RepoID) {
	if r.attachmentBlobs == nil || id == "" {
		return
	}
	log := zerowrap.FromCtx(ctx)
	prefix := (domain.Attachment{RepoID: id}).BlobKey()
	if err := r.attachmentBlobs.List(ctx, prefix, func(info ports.BlobInfo) error {
		if err := r.attachmentBlobs.Delete(ctx, info.Key); err != nil {
			log.Warn().Err(err).Str("blob", info.Key).Msg("remove attachment blob of deleted repository")
		}
		return nil
	}); err != nil {
		log.Warn().Err(err).Str("repo_id", string(id)).Msg("list attachment blobs of deleted repository")
	}
}
