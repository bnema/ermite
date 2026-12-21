// SPDX-License-Identifier: AGPL-3.0-or-later

// Package usecase holds the use cases of ermite. It depends on the domain and on
// the ports only.
package usecase

import (
	"context"
	"errors"
	"fmt"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Repos are the repository use cases.
type Repos struct {
	meta            ports.RepoMetaStore
	git             ports.GitRepos
	bus             ports.EventBus
	clock           ports.Clock
	newRepoID       func() domain.RepoID
	ci              ports.CIRunCleaner // nil: no CI logs to remove
	autoMerge       ports.AutoMergeTrigger
	mergeGate       ports.MergeGate
	mirror          ports.MirrorTrigger      // nil: no outbound mirror
	langs           ports.LanguageTrigger    // nil: no language count
	langStore       ports.LanguageStore      // nil: no languages in views
	releases        ports.ReleaseRepoCleaner // nil: no release blobs to remove
	attachmentBlobs ports.BlobStore
	renameReady     ports.RenameReadiness // nil: no rename
}

var _ ports.RepoService = (*Repos)(nil)

// NewRepos builds the repository use cases over their ports. Changes are
// published on bus.
func NewRepos(meta ports.RepoMetaStore, git ports.GitRepos, bus ports.EventBus, clock ports.Clock) *Repos {
	return &Repos{meta: meta, git: git, bus: bus, clock: clock, newRepoID: domain.NewRepoID}
}

// WithRepoIDSource overrides the repository ID generator. Call it before serving requests.
func (r *Repos) WithRepoIDSource(generate func() domain.RepoID) *Repos {
	r.newRepoID = generate
	return r
}

// WithMirror makes a default-branch change notify outbound mirrors. Call it
// before the first request; it returns r.
func (r *Repos) WithMirror(t ports.MirrorTrigger) *Repos {
	r.mirror = t
	return r
}

// WithLanguages makes a default-branch change queue the language count and
// View add the stored one. Call it before the first request; it returns r.
func (r *Repos) WithLanguages(t ports.LanguageTrigger, s ports.LanguageStore) *Repos {
	r.langs, r.langStore = t, s
	return r
}

// WithReleases makes Delete remove release blobs after metadata deletion.
// Call it before the first request; it returns r.
func (r *Repos) WithReleases(c ports.ReleaseRepoCleaner) *Repos {
	r.releases = c
	return r
}

// WithAttachmentBlobs enables attachment blob cleanup after repository deletion.
// Call it before the first request.
func (r *Repos) WithAttachmentBlobs(blobs ports.BlobStore) *Repos {
	r.attachmentBlobs = blobs
	return r
}

// WithRenameReadiness lets Update rename repositories once the CI secrets are
// bound to repository IDs and the journal entries carry them; without it
// every rename is refused. Call it before the first request; it returns r.
func (r *Repos) WithRenameReadiness(ready ports.RenameReadiness) *Repos {
	r.renameReady = ready
	return r
}

// WithCIRunCleaner makes Delete remove the CI logs of the repository. Call it
// before the first request; it returns r.
func (r *Repos) WithCIRunCleaner(c ports.CIRunCleaner) *Repos {
	r.ci = c
	return r
}

// Create makes a repository and publishes RepoCreated: it stages a bare repository, records the
// metadata (which fails with domain.ErrAlreadyExists if the name is taken,
// also when a concurrent Create wins) and publishes the directory. A failure
// after the metadata is written removes it again and discards the staged
// repository.
//
// The principal needs repo:write on the name and no branch prefixes: anonymous
// callers get domain.ErrUnauthenticated, other callers without it (a token
// limited to some branches included) domain.ErrForbidden.
func (r *Repos) Create(ctx context.Context, p domain.Principal, params ports.CreateRepoParams) (domain.Repo, error) {
	return r.create(ctx, p, params, r.meta.Create)
}

func (r *Repos) create(ctx context.Context, p domain.Principal, params ports.CreateRepoParams, store func(context.Context, domain.Repo) error) (domain.Repo, error) {
	if params.Name.IsZero() {
		return domain.Repo{}, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	if p.IsAnonymous() {
		return domain.Repo{}, domain.ErrUnauthenticated
	}
	if !canCreateRepo(p) {
		return domain.Repo{}, domain.ErrForbidden
	}
	if err := validateDescription(params.Description); err != nil {
		return domain.Repo{}, err
	}
	topics, err := domain.NormalizeTopics(params.Topics)
	if err != nil {
		return domain.Repo{}, err
	}
	vis := params.Visibility
	if vis == "" {
		vis = domain.VisibilityPrivate
	}
	if _, err := domain.ParseVisibility(vis.String()); err != nil {
		return domain.Repo{}, err
	}
	repo := domain.Repo{
		ID:          r.newRepoID(),
		Name:        params.Name,
		Description: params.Description,
		Topics:      topics,
		Visibility:  vis,
		CreatedAt:   r.clock.Now().UTC(),
		Settings:    domain.DefaultRepoSettings(),
	}

	log := zerowrap.FromCtx(ctx)
	// Cleanup must finish even when the caller gives up.
	cleanup := context.WithoutCancel(ctx)

	id, err := r.git.Stage(ctx)
	if err != nil {
		return domain.Repo{}, fmt.Errorf("stage repository %q: %w", repo.Name, err)
	}
	if err := store(ctx, repo); err != nil {
		r.discard(cleanup, id)
		if errors.Is(err, domain.ErrAlreadyExists) {
			return domain.Repo{}, fmt.Errorf("repository %q: %w", repo.Name, domain.ErrAlreadyExists)
		}
		return domain.Repo{}, fmt.Errorf("store repository %q: %w", repo.Name, err)
	}
	if err := r.git.Publish(ctx, id, repo.ID); err != nil {
		// The metadata goes back with the staged directory; ErrNotFound means
		// a concurrent Delete removed it already.
		if derr := r.meta.Delete(cleanup, repo.Name, repo.ID); derr != nil && !errors.Is(derr, domain.ErrNotFound) {
			log.Error().Err(derr).Str("repo", repo.Name.String()).Msg("remove metadata after failed publish")
		}
		r.discard(cleanup, id)
		if errors.Is(err, domain.ErrAlreadyExists) {
			return domain.Repo{}, fmt.Errorf("repository %q: directory %w", repo.Name, domain.ErrAlreadyExists)
		}
		return domain.Repo{}, fmt.Errorf("publish repository %q: %w", repo.Name, err)
	}
	// Publish does not read the metadata: a Delete that ran between
	// meta.Create and Publish found no directory to trash and left this one
	// without metadata. Claiming the name checks the metadata again, trashes
	// the directory when it is gone, and only then removes a redirect the name
	// held. This narrows the window without closing it: a Delete after this
	// check can still publish RepoDeleted before RepoCreated, and watchers then
	// read the repository again and drop the stale event.
	switch err := r.meta.ClaimName(cleanup, repo.ID); {
	case errors.Is(err, domain.ErrNotFound):
		// ErrNotFound: the directory is gone already (trashed meanwhile).
		if terr := r.git.Trash(cleanup, repo.ID); terr != nil && !errors.Is(terr, domain.ErrNotFound) {
			log.Error().Err(terr).Str("repo", repo.Name.String()).Msg("trash repository deleted while being created")
		}
		return domain.Repo{}, fmt.Errorf("repository %q deleted while being created: %w", repo.Name, domain.ErrConflict)
	case err != nil:
		// The directory is published and the metadata was stored: the
		// repository exists. A redirect left on its name never wins over it.
		log.Warn().Err(err).Str("repo", repo.Name.String()).Msg("claim repository name after publish")
	}
	log.Info().Str("repo", repo.Name.String()).Str("visibility", vis.String()).Msg("repository created")
	r.bus.Publish(ctx, domain.RepoCreated{Repo: repo.Name, RepoID: repo.ID, Visibility: repo.Visibility, At: repo.CreatedAt})
	return repo, nil
}

func (r *Repos) discard(ctx context.Context, id ports.StagedID) {
	if err := r.git.Discard(ctx, id); err != nil {
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("staged", string(id)).Msg("discard staged repository")
	}
}

// lookupRepo reads the metadata of a repository: domain.ErrInvalidName for the
// zero name, domain.ErrNotFound for a missing repository. Access rules are the
// caller's.
func lookupRepo(ctx context.Context, meta ports.RepoMetaStore, name domain.RepoName) (domain.Repo, error) {
	if name.IsZero() {
		return domain.Repo{}, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	return meta.Get(ctx, name)
}

// Get returns a repository. A repository the principal may not read answers
// domain.ErrNotFound, like a missing one.
func (r *Repos) Get(ctx context.Context, p domain.Principal, name domain.RepoName) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, r.meta, name)
	if err != nil {
		return domain.Repo{}, err
	}
	if !canRead(p, repo) {
		return domain.Repo{}, domain.ErrNotFound
	}
	return repo, nil
}

// CurrentName returns the current name of the repository that former is a
// former name of, for the redirects of the web and of Git over HTTPS. It is
// domain.ErrNotFound when former is no former name of a live repository, and
// when the principal may not read that repository, like a missing one.
func (r *Repos) CurrentName(ctx context.Context, p domain.Principal, former domain.RepoName) (domain.RepoName, error) {
	return currentName(ctx, r.meta, p, former)
}

// currentName is Repos.CurrentName over meta.
func currentName(ctx context.Context, meta ports.RepoMetaStore, p domain.Principal, former domain.RepoName) (domain.RepoName, error) {
	if former.IsZero() {
		return domain.RepoName{}, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	id, err := meta.LookupFormerName(ctx, former)
	if err != nil {
		return domain.RepoName{}, err
	}
	repo, err := meta.GetByID(ctx, id)
	if err != nil {
		return domain.RepoName{}, err
	}
	if !canRead(p, repo) {
		return domain.RepoName{}, domain.ErrNotFound
	}
	return repo.Name, nil
}

// List returns the repositories the principal may read, ordered by name.
func (r *Repos) List(ctx context.Context, p domain.Principal) ([]domain.Repo, error) {
	all, err := r.meta.List(ctx)
	if err != nil {
		return nil, err
	}
	visible := make([]domain.Repo, 0, len(all))
	for _, repo := range all {
		if canRead(p, repo) {
			visible = append(visible, repo)
		}
	}
	return visible, nil
}

// MoveNamedDirs moves the Git directory of every repository with metadata
// from its name to its ID (GitRepos.MoveNamedDir), at startup before
// Reconcile. It is safe to run again after a crash: what moved already is
// skipped. A failure for one repository, such as one with both directories,
// does not stop the others: every failure is returned, joined, once all were
// tried. The other entries of repos/ are left to Reconcile. It returns how
// many directories moved.
func (r *Repos) MoveNamedDirs(ctx context.Context) (int, error) {
	log := zerowrap.FromCtx(ctx)
	metas, err := r.meta.List(ctx)
	if err != nil {
		return 0, fmt.Errorf("list repository metadata: %w", err)
	}
	moved := 0
	var errs []error
	for _, m := range metas {
		ok, err := r.git.MoveNamedDir(ctx, m.Name, m.ID)
		if ok {
			moved++
			log.Info().Str("repo", m.Name.String()).Str("repo_id", string(m.ID)).Msg("repository directory moved to its ID")
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return moved, errors.Join(errs...)
	}
	log.Info().Int("moved", moved).Int("repos", len(metas)).Msg("repository directories named by ID")
	return moved, nil
}

// ReconcileReport tells what Reconcile found.
type ReconcileReport struct {
	// Orphans are repository directories whose ID has no metadata. They are
	// left untouched: no name can be invented for them.
	Orphans []domain.RepoID
	// MissingDirs are repositories with metadata and no directory. They are
	// left untouched.
	MissingDirs []domain.RepoName
	// InvalidDirs are directory entries that cannot be repositories.
	InvalidDirs []string
}

// Reconcile checks the repository directories against the metadata at
// startup: it removes staging leftovers and reports, without touching them,
// the invalid directory entries, the directories whose ID has no metadata and
// the metadata without a directory.
func (r *Repos) Reconcile(ctx context.Context) (ReconcileReport, error) {
	log := zerowrap.FromCtx(ctx)
	var rep ReconcileReport

	if err := r.git.PurgeStaging(ctx); err != nil {
		return rep, fmt.Errorf("purge staging: %w", err)
	}
	dirs, err := r.git.List(ctx)
	if err != nil {
		return rep, fmt.Errorf("list repository directories: %w", err)
	}
	metas, err := r.meta.List(ctx)
	if err != nil {
		return rep, fmt.Errorf("list repository metadata: %w", err)
	}

	for _, entry := range dirs.Invalid {
		log.Warn().Str("entry", entry).Msg("skip directory that is not a repository directory")
	}
	rep.InvalidDirs = dirs.Invalid

	hasMeta := make(map[domain.RepoID]bool, len(metas))
	for _, m := range metas {
		hasMeta[m.ID] = true
	}
	hasDir := make(map[domain.RepoID]bool, len(dirs.IDs))
	for _, id := range dirs.IDs {
		hasDir[id] = true
		if !hasMeta[id] {
			log.Warn().Str("repo_id", string(id)).Msg("repository directory without metadata, left untouched")
			rep.Orphans = append(rep.Orphans, id)
		}
	}
	for _, m := range metas {
		if !hasDir[m.ID] {
			log.Error().Str("repo", m.Name.String()).Str("repo_id", string(m.ID)).Msg("repository metadata without a directory, left untouched")
			rep.MissingDirs = append(rep.MissingDirs, m.Name)
		}
	}
	return rep, nil
}

// WithAutoMerge installs the settings-change trigger before serving requests.
func (r *Repos) WithAutoMerge(t ports.AutoMergeTrigger) *Repos { r.autoMerge = t; return r }

// WithMergeGate installs the settings-write gate before serving requests.
func (r *Repos) WithMergeGate(g ports.MergeGate) *Repos { r.mergeGate = g; return r }
