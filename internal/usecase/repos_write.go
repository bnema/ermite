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
	branch, err := r.git.HeadBranch(ctx, repo.ID)
	if err != nil && !errors.Is(err, domain.ErrNotFound) {
		return ports.RepoView{}, fmt.Errorf("read default branch of %q: %w", repo.Name, err)
	}
	view := ports.RepoView{Repo: repo, DefaultBranch: branch}
	if r.langStore != nil {
		// Best effort: a failure leaves the languages out. The record is read
		// by the ID, never one of another repository of that name; its
		// creation time guards a record left from before the re-key.
		rec, ok, err := r.langStore.Get(ctx, repo.ID)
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
// merge settings and archived state of a repository, renames it, and publishes RepoUpdated
// and RepoRenamed. The principal needs repo:admin on it (see adminAccess for what the others
// learn) and no branch prefixes. At least one field must be set, else domain.ErrInvalid. A
// default branch that does not exist gives domain.ErrPreconditionFailed; nothing is written
// before every check passed (see validateUpdate, and validateRename for a new name).
//
// The metadata is written first, then HEAD, then the name. The writes are not
// one batch: the store renames in a batch of its own (RepoMetaStore.Rename),
// and the rename comes last so that every other field is applied under the
// repository's ID before its name moves. When HEAD or the rename fails after
// the metadata was stored, RepoUpdated is still published for the stored
// metadata and the error is returned; a rename that fails leaves the old name.
// A HEAD failure after the metadata was stored prevents the rename: the error
// is returned and the repository keeps its name.
// RepoUpdated, when something besides the name changed, comes before
// RepoRenamed.
func (r *Repos) Update(ctx context.Context, p domain.Principal, name domain.RepoName, params ports.UpdateRepoParams) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, r.meta, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if err := adminAccess(p, repo); err != nil {
		return domain.Repo{}, err
	}
	if params.ExpectedID != "" && params.ExpectedID != repo.ID {
		return domain.Repo{}, fmt.Errorf("%w: repository changed, reload before editing", domain.ErrConflict)
	}
	if repo.Archived && (params.Archived == nil || *params.Archived) {
		return domain.Repo{}, domain.ErrArchived
	}
	before := repo
	if err := r.validateUpdate(ctx, p, before, &params); err != nil {
		return domain.Repo{}, err
	}
	rename := params.NewName != nil && *params.NewName != name
	metaFields := params.Description != nil || params.Topics != nil || params.Visibility != nil || params.AllowedMergeModes != nil ||
		params.AllowAutoMerge != nil || params.CIAutoCancel != nil || params.Issues != nil || params.Archived != nil
	if !metaFields && params.DefaultBranch == nil && !rename {
		return repo, nil // the current name alone: nothing to do
	}

	// Metadata first, then HEAD, then the name. When moving HEAD or renaming
	// fails after the metadata was stored, the stored change is still
	// published as RepoUpdated (a repository made private must be withdrawn
	// from the watchers) and the call then fails with that error. The branch
	// and the new name were checked above, so the remaining causes are a
	// vanished repository, a name taken meanwhile or an I/O failure.
	metaDone := false
	if metaFields {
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
	headErr := r.moveHead(ctx, name, repo.ID, params.DefaultBranch)
	if headErr != nil && !metaDone {
		return domain.Repo{}, headErr
	}
	changed := metaDone || (params.DefaultBranch != nil && headErr == nil)
	var renameErr error
	renamed := repo
	if rename && headErr == nil {
		renamed, renameErr = r.renameStored(ctx, name, before.ID, *params.NewName)
		if renameErr != nil && !changed {
			return domain.Repo{}, renameErr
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
		Bool("renamed", rename && headErr == nil && renameErr == nil).
		Str("principal", p.Label()).Str("token_id", p.TokenID()).
		Msg("repository updated")
	if changed {
		r.bus.Publish(ctx, domain.RepoUpdated{
			Repo: name, At: r.clock.Now().UTC(),
			RepoID: repo.ID, Visibility: repo.Visibility, Previous: before.Visibility, CreatedAt: repo.CreatedAt,
		})
	}
	if err := errors.Join(headErr, renameErr); err != nil {
		return domain.Repo{}, err
	}
	if rename {
		r.bus.Publish(ctx, domain.RepoRenamed{
			RepoID: renamed.ID, OldName: name, Repo: renamed.Name, At: r.clock.Now().UTC(),
			Visibility: renamed.Visibility, Previous: before.Visibility, CreatedAt: renamed.CreatedAt,
		})
	}
	return renamed, nil
}

// validateUpdate checks every field of params against the repository before,
// normalizing them in place; it writes nothing.
func (r *Repos) validateUpdate(ctx context.Context, p domain.Principal, before domain.Repo, params *ports.UpdateRepoParams) error {
	if params.Description == nil && params.Topics == nil && params.Visibility == nil && params.DefaultBranch == nil &&
		params.AllowedMergeModes == nil && params.AllowAutoMerge == nil && params.CIAutoCancel == nil && params.Issues == nil &&
		params.Archived == nil && params.NewName == nil {
		return fmt.Errorf("%w: nothing to update", domain.ErrInvalid)
	}
	if params.AllowedMergeModes != nil {
		modes, err := domain.NormalizeMergeModes(*params.AllowedMergeModes)
		if err != nil {
			return err
		}
		params.AllowedMergeModes = &modes
	}
	if params.Issues != nil {
		mode, err := domain.ParseIssuesMode(params.Issues.String())
		if err != nil {
			return err
		}
		params.Issues = &mode
	}
	if params.Description != nil {
		if err := validateDescription(*params.Description); err != nil {
			return err
		}
	}
	if params.Topics != nil {
		topics, err := domain.NormalizeTopics(*params.Topics)
		if err != nil {
			return err
		}
		params.Topics = &topics
	}
	if params.Visibility != nil {
		if _, err := domain.ParseVisibility(params.Visibility.String()); err != nil {
			return err
		}
	}
	if params.NewName != nil {
		if err := r.validateRename(ctx, p, before, *params); err != nil {
			return err
		}
	}
	if params.DefaultBranch != nil {
		if *params.DefaultBranch == "" {
			return fmt.Errorf("%w: default branch is empty", domain.ErrInvalid)
		}
		ok, err := r.git.HasBranch(ctx, before.ID, *params.DefaultBranch)
		if err != nil {
			return fmt.Errorf("check branch %q of %q: %w", *params.DefaultBranch, before.Name, err)
		}
		if !ok {
			return fmt.Errorf("%w: branch %q does not exist", domain.ErrPreconditionFailed, *params.DefaultBranch)
		}
	}
	return nil
}

// validateRename checks the new name of params for the repository before:
// a valid name (domain.ErrInvalidName), a principal without a repository
// limit (domain.ErrForbidden; adminAccess refused branch prefixes already),
// and, for another name than the current one (which changes nothing), a
// repository that is not archived after the request (domain.ErrArchived; one
// archived before is refused by Update unless the request unarchives it), the
// startup passes a rename needs completed (domain.ErrPreconditionFailed, see
// checkRenameReady) and a name no other repository has (domain.ErrAlreadyExists).
// The store checks the name again when it renames.
func (r *Repos) validateRename(ctx context.Context, p domain.Principal, before domain.Repo, params ports.UpdateRepoParams) error {
	newName := *params.NewName
	if _, err := domain.ParseRepoName(newName.String()); err != nil {
		return err
	}
	if p.IsRepoRestricted() || p.IsBranchLimited() {
		return fmt.Errorf("%w: a token limited to repositories or branches may not rename a repository", domain.ErrForbidden)
	}
	if newName == before.Name {
		return nil
	}
	if params.Archived != nil && *params.Archived {
		return fmt.Errorf("%w: an archived repository cannot be renamed", domain.ErrArchived)
	}
	if err := r.checkRenameReady(ctx); err != nil {
		return err
	}
	switch other, err := r.meta.Get(ctx, newName); {
	case err == nil && other.ID != before.ID:
		return fmt.Errorf("repository %q: %w", newName, domain.ErrAlreadyExists)
	case err != nil && !errors.Is(err, domain.ErrNotFound):
		return fmt.Errorf("check the name %q: %w", newName, err)
	}
	return nil
}

// checkRenameReady refuses a rename (domain.ErrPreconditionFailed) until the
// one-time startup passes completed: the CI secrets bound to the repository
// IDs, else a secret sealed with the old name would no longer open, and the
// journal entries filled with them, else an older entry written under the
// old name would go to the repository that takes it.
func (r *Repos) checkRenameReady(ctx context.Context) error {
	if r.renameReady == nil {
		return fmt.Errorf("%w: repositories cannot be renamed here", domain.ErrPreconditionFailed)
	}
	bound, err := r.renameReady.SecretsBoundToID(ctx)
	if err != nil {
		return fmt.Errorf("check that the CI secrets are bound to repository IDs: %w", err)
	}
	if !bound {
		return fmt.Errorf("%w: repositories cannot be renamed until the CI secrets are bound to repository IDs (configure the secrets key and restart)", domain.ErrPreconditionFailed)
	}
	filled, err := r.renameReady.JournalIDsFilled(ctx)
	if err != nil {
		return fmt.Errorf("check that the journal entries carry repository IDs: %w", err)
	}
	if !filled {
		return fmt.Errorf("%w: repositories cannot be renamed until the journal entries carry repository IDs (restart to complete it)", domain.ErrPreconditionFailed)
	}
	return nil
}

// moveHead points HEAD of the repository of ID id, named name, to branch when
// it is not nil, and tells the mirrors and the language count.
func (r *Repos) moveHead(ctx context.Context, name domain.RepoName, id domain.RepoID, branch *string) error {
	if branch == nil {
		return nil
	}
	if err := r.git.SetDefaultBranch(ctx, id, *branch); err != nil {
		return fmt.Errorf("set default branch of %q: %w", name, err)
	}
	if r.mirror != nil {
		// The default branch decides which refs are mirrored.
		r.mirror.OnPush(ctx, id, []domain.RefUpdate{{Ref: "HEAD"}})
	}
	if r.langs != nil {
		r.langs.OnRepoChanged(ctx, id) // the count follows the default branch
	}
	return nil
}

// renameStored gives the repository of ID id, named name, the name newName in
// the store. Nothing else moves: the keys and the Git directory of the
// repository are named by its ID.
func (r *Repos) renameStored(ctx context.Context, name domain.RepoName, id domain.RepoID, newName domain.RepoName) (domain.Repo, error) {
	repo, err := r.meta.Rename(ctx, id, name, newName)
	if errors.Is(err, domain.ErrAlreadyExists) {
		return domain.Repo{}, fmt.Errorf("repository %q: %w", newName, domain.ErrAlreadyExists)
	}
	if err != nil {
		return domain.Repo{}, fmt.Errorf("rename repository %q to %q: %w", name, newName, err)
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
// adminAccess) and no branch prefixes. A repository whose directory is already
// gone, left by a delete that failed half way, loses its metadata: calling
// Delete again completes it.
//
// The metadata delete is pinned to the ID authorized: when the name names
// another repository by then (deleted and created again), it is
// domain.ErrNotFound, none of the replacement's data (CI logs, release and
// attachment blobs) is removed and no RepoDeleted is published. The move to
// the trash is pinned to the ID too: the directory is named by the ID, so a
// replacement's directory is never trashed.
func (r *Repos) Delete(ctx context.Context, p domain.Principal, name domain.RepoName) error {
	repo, err := lookupRepo(ctx, r.meta, name)
	if err != nil {
		return err
	}
	if err := adminAccess(p, repo); err != nil {
		return err
	}
	log := zerowrap.FromCtx(ctx)
	switch err := r.git.Trash(ctx, repo.ID); {
	case errors.Is(err, domain.ErrNotFound):
		log.Warn().Str("repo", name.String()).Msg("repository directory already gone, removing its metadata")
	case err != nil:
		return fmt.Errorf("trash repository %q: %w", name, err)
	}
	// Listed before the records go, since the logs are found by run id and
	// the blobs by asset; acted on only once the metadata of repo.ID is gone.
	runIDs, assets := r.repoContents(ctx, repo)
	if err := r.meta.Delete(ctx, name, repo.ID); err != nil {
		return fmt.Errorf("delete metadata of %q: %w", name, err)
	}
	r.removeRepoContents(context.WithoutCancel(ctx), repo, runIDs, assets)
	log.Info().Str("repo", name.String()).Str("principal", p.Label()).Str("token_id", p.TokenID()).Msg("repository deleted")
	r.bus.Publish(ctx, domain.RepoDeleted{Repo: name, RepoID: repo.ID, Visibility: repo.Visibility, At: r.clock.Now().UTC(), CreatedAt: repo.CreatedAt})
	return nil
}

// repoContents lists the CI runs and the release assets of the repository;
// a listing that fails is logged and left to the sweeps.
func (r *Repos) repoContents(ctx context.Context, repo domain.Repo) ([]int64, []domain.ReleaseAsset) {
	log := zerowrap.FromCtx(ctx)
	name := repo.Name
	var runIDs []int64
	if r.ci != nil {
		if ids, err := r.ci.RunIDs(ctx, repo.ID); err == nil {
			runIDs = ids
		} else {
			log.Warn().Err(err).Str("repo", name.String()).Msg("list the CI runs of the repository; their logs are left to the sweep")
		}
	}
	var assets []domain.ReleaseAsset
	if r.releases != nil {
		var err error
		assets, err = r.releases.AssetsOf(ctx, repo.ID)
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
	r.ci.ForgetRepo(repo.ID)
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
