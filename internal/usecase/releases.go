// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Releases manages release metadata and blob contents. Construct once per server.
type Releases struct {
	store   ports.ReleaseStore
	blobs   ports.BlobStore
	repos   ports.RepoMetaStore
	reader  ports.RepoReader
	tags    ports.ReleaseTagWriter
	pushes  ports.ReleaseTagPushes
	bus     ports.EventBus
	clock   ports.Clock
	limits  ports.ReleaseLimits
	uploads chan struct{}
	sweepMu sync.Mutex
	misses  map[int64]int
	journal ports.JournalRecorder // nil: no activity journal
}

var _ ports.ReleaseService = (*Releases)(nil)
var _ ports.ReleaseTagTrigger = (*Releases)(nil)
var _ ports.ReleaseRepoCleaner = (*Releases)(nil)
var _ ports.ReleaseSweeper = (*Releases)(nil)

// NewReleases constructs the release service. Zero limits select the defaults.
// pushes must be the shared Pushes instance, so created tags notify every hook.
func NewReleases(store ports.ReleaseStore, blobs ports.BlobStore, repos ports.RepoMetaStore, reader ports.RepoReader, tags ports.ReleaseTagWriter, pushes ports.ReleaseTagPushes, bus ports.EventBus, clock ports.Clock, limits ports.ReleaseLimits) *Releases {
	if limits.AssetMax == 0 {
		limits.AssetMax = domain.DefaultReleaseAssetMax
	}
	if limits.AssetsMax == 0 {
		limits.AssetsMax = domain.DefaultReleaseAssetsMax
	}
	if limits.Quota == 0 {
		limits.Quota = domain.DefaultReleaseQuota
	}
	return &Releases{store: store, blobs: blobs, repos: repos, reader: reader, tags: tags, pushes: pushes, bus: bus, clock: clock, limits: limits, uploads: make(chan struct{}, 16), misses: make(map[int64]int)}
}

func (r *Releases) readable(ctx context.Context, p domain.Principal, name domain.RepoName) (domain.Repo, error) {
	repo, err := lookupRepo(ctx, r.repos, name)
	if err == nil && !canRead(p, repo) {
		err = domain.ErrNotFound
	}
	return repo, err
}

// releaseFullWriter may change every release of name.
func releaseFullWriter(p domain.Principal, repo domain.Repo) bool {
	return !p.IsBranchLimited() && (p.Allows(domain.ScopeReleaseWrite, repo.Name, repo.ID) || p.JobPermits(domain.PermContents, domain.PermissionWrite, repo.Name, repo.ID))
}

// releaseWriter may change some releases of name, so it sees drafts.
func releaseWriter(p domain.Principal, repo domain.Repo) bool {
	return releaseFullWriter(p, repo) || (!p.IsBranchLimited() && p.Allows(domain.ScopeReleaseDraft, repo.Name, repo.ID))
}

// releaseAccess says what a writer may change: every release, or drafts only
// (release:draft). Draft-only checks run inside the versioned release writes,
// so a concurrent publish makes them retry and fail.
type releaseAccess struct{ draftOnly bool }

// draft refuses a draft-only writer a release that is, or ever was, published.
func (a releaseAccess) draft(rel domain.Release) error {
	if a.draftOnly && (!rel.Draft || rel.EverPublished) {
		return fmt.Errorf("%w: release:draft only changes never-published drafts", domain.ErrForbidden)
	}
	return nil
}

// full refuses a draft-only writer an operation reserved to release:write.
func (a releaseAccess) full(what string) error {
	if a.draftOnly {
		return fmt.Errorf("%w: release:draft cannot %s", domain.ErrForbidden, what)
	}
	return nil
}

func (r *Releases) writable(ctx context.Context, p domain.Principal, name domain.RepoName) (domain.Repo, releaseAccess, error) {
	repo, err := r.readable(ctx, p, name)
	if err != nil {
		return repo, releaseAccess{}, err
	}
	if p.IsBranchLimited() {
		return repo, releaseAccess{}, fmt.Errorf("%w: a branch-limited token cannot manage releases", domain.ErrForbidden)
	}
	if releaseWriter(p, repo) {
		if repo.Archived {
			return repo, releaseAccess{}, domain.ErrArchived
		}
		return repo, releaseAccess{draftOnly: !releaseFullWriter(p, repo)}, nil
	}
	if p.IsAnonymous() {
		return repo, releaseAccess{}, domain.ErrUnauthenticated
	}
	return repo, releaseAccess{}, domain.ErrForbidden
}

// updateReleases runs fn and applies its write, again on a concurrent change.
// Every attempt is pinned to the ID of meta, the repository the caller loaded
// and authorized: once another repository holds its name, the write fails with
// domain.ErrNotFound and is not retried.
func (r *Releases) updateReleases(ctx context.Context, meta domain.Repo, fn func(*ports.ReleaseWrite) error) error {
	repo := meta.Name
	const releaseTries = 256
	for range releaseTries {
		if err := ctx.Err(); err != nil {
			return err
		}
		used, v, err := r.store.ReleaseUsage(ctx, meta.ID)
		if err != nil {
			return err
		}
		w := ports.ReleaseWrite{Repo: repo, RepoID: meta.ID, Used: used, UsageVersion: v}
		if err = fn(&w); err != nil {
			return err
		}
		if len(w.PutReleases) > 0 || len(w.DeleteReleases) > 0 {
			w.SetLatest = true
			all, err := r.store.ListReleases(ctx, meta.ID)
			if err != nil {
				return err
			}
			byID := make(map[int64]domain.Release, len(all)+len(w.PutReleases))
			for _, rel := range all {
				byID[rel.ID] = rel
			}
			for _, rel := range w.DeleteReleases {
				delete(byID, rel.ID)
			}
			for _, rel := range w.PutReleases {
				byID[rel.ID] = rel
			}
			all = all[:0]
			for _, rel := range byID {
				all = append(all, rel)
			}
			if latest, ok := domain.LatestRelease(all); ok {
				w.LatestID = latest.ID
			}
		}
		err = r.store.ApplyReleases(ctx, w)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		return err
	}
	return fmt.Errorf("%w: releases of %s keep changing, try again", domain.ErrUnavailable, repo)
}
func (r *Releases) resolve(ctx context.Context, repo domain.RepoID, rev string) (domain.ObjectID, error) {
	v, err := domain.ParseRevision(rev)
	if err != nil {
		return domain.ObjectID{}, err
	}
	got, err := r.reader.ResolveRevision(ctx, repo, v)
	return got.CommitID, err
}

// resolveTarget resolves a requested target_commitish to a commit. A missing
// or malformed revision is invalid; other failures pass through unchanged.
func (r *Releases) resolveTarget(ctx context.Context, repo domain.RepoID, target string) (domain.ObjectID, error) {
	oid, err := r.resolve(ctx, repo, target)
	if errors.Is(err, domain.ErrNotFound) || errors.Is(err, domain.ErrInvalidRevision) {
		return oid, fmt.Errorf("%w: target_commitish %q: %v", domain.ErrInvalid, target, err)
	}
	return oid, err
}

// authorizedRepo reads the repository of ID id, the one authorized, and
// checks that it is still named name: a repository deleted (even when created
// again under its name) is domain.ErrNotFound, like a release write
// (ApplyReleases). A repository no longer named name answers the plain
// domain.ErrNotFound of a missing one, so the caller cannot tell them apart;
// the detail is logged.
func (r *Releases) authorizedRepo(ctx context.Context, name domain.RepoName, id domain.RepoID) (domain.Repo, error) {
	if id == "" {
		return domain.Repo{}, domain.ErrNotFound
	}
	repo, err := r.repos.GetByID(ctx, id)
	if errors.Is(err, domain.ErrNotFound) {
		return domain.Repo{}, err
	}
	if err != nil {
		return domain.Repo{}, fmt.Errorf("get repository %s: %w", id, err)
	}
	if repo.Name != name {
		ctxLog(ctx).Debug().Str("repo", name.String()).Msg("release write: repository replaced since its authorization")
		return domain.Repo{}, domain.ErrNotFound
	}
	return repo, nil
}

// stillAuthorized returns err, a result read from the repository named name
// (a validation failure), unless that repository is no longer the one of ID
// id: then the result belongs to another repository and the caller gets
// domain.ErrNotFound, as for any write to a replaced repository.
func (r *Releases) stillAuthorized(ctx context.Context, name domain.RepoName, id domain.RepoID, err error) error {
	if _, e := r.authorizedRepo(ctx, name, id); e != nil {
		return e
	}
	return err
}

// bind resolves the release tag. A draft of a missing tag keeps the requested
// target, checked only when given (check); publishing creates the tag there,
// under the ref rules of a push of that tag by p (access is the release
// rules': release:write needs no repo:write). id is the ID of the repository
// authorized: it is checked again right before each step that acts on the
// repository named rel.Repo (the ref rules, the push record). The tag itself
// is written by ID, so it never lands in a repository created again under
// the name: a repository deleted meanwhile only makes the write fail.
func (r *Releases) bind(ctx context.Context, p domain.Principal, id domain.RepoID, rel *domain.Release, target string, check bool) error {
	oid, err := r.resolve(ctx, id, "refs/tags/"+rel.Tag)
	if errors.Is(err, domain.ErrNotFound) {
		if rel.Draft {
			if check && target != "" {
				if _, err = r.resolveTarget(ctx, id, target); err != nil {
					return r.stillAuthorized(ctx, rel.Repo, id, err)
				}
			}
			rel.TargetCommitish = target
			return nil
		}
		if target == "" {
			return r.stillAuthorized(ctx, rel.Repo, id, fmt.Errorf("%w: tag %q does not exist; give target_commitish to create it", domain.ErrPreconditionFailed, rel.Tag))
		}
		if r.pushes == nil {
			return fmt.Errorf("%w: release tag creation is not configured", domain.ErrUnavailable)
		}
		oid, err = r.resolveTarget(ctx, id, target)
		if err != nil {
			return r.stillAuthorized(ctx, rel.Repo, id, err)
		}
		// The commit is in the repository already: nothing is in quarantine.
		update := []domain.RefUpdate{{Ref: "refs/tags/" + rel.Tag, Old: domain.ZeroOID, New: oid.String()}}
		if _, err := r.authorizedRepo(ctx, rel.Repo, id); err != nil {
			return err
		}
		if err := r.pushes.CheckRefRules(ctx, p, rel.Repo, id, update, ports.PushObjects{}); err != nil {
			return r.stillAuthorized(ctx, rel.Repo, id, err)
		}
		if _, err := r.authorizedRepo(ctx, rel.Repo, id); err != nil {
			return err
		}
		err = r.tags.CreateTag(ctx, id, rel.Tag, oid)
		if errors.Is(err, domain.ErrAlreadyExists) {
			oid, err = r.resolve(ctx, id, "refs/tags/"+rel.Tag)
		} else if err == nil {
			if _, err = r.authorizedRepo(ctx, rel.Repo, id); err == nil {
				err = r.pushes.Record(ctx, p, rel.Repo, id, update)
			}
		}
	}
	if err != nil {
		return err
	}
	rel.TargetCommitish = oid.String()
	return nil
}

// pin makes rel the only release of the repository of the write (w.RepoID)
// marked latest.
func (r *Releases) pin(ctx context.Context, w *ports.ReleaseWrite, rel domain.Release) error {
	if !rel.MakeLatest {
		return nil
	}
	all, err := r.store.ListReleases(ctx, w.RepoID)
	if err != nil {
		return err
	}
	for _, other := range all {
		if other.ID != rel.ID && other.MakeLatest {
			other.MakeLatest = false
			w.PutReleases = append(w.PutReleases, other)
		}
	}
	return nil
}

// WithJournal makes the publication of a release a journal entry. Call it
// before the first release; it returns r.
func (r *Releases) WithJournal(j ports.JournalRecorder) *Releases {
	r.journal = j
	return r
}

func (r *Releases) emit(ctx context.Context, repo domain.Repo, rel domain.Release, kind string) {
	at := r.clock.Now()
	var ev domain.Event
	switch kind {
	case "published":
		record(ctx, r.journal, domain.JournalEntry{
			At: at, Repo: rel.Repo, Kind: domain.JournalReleasePublished, Actor: rel.Author, Title: rel.Title, Ref: rel.Tag,
		})
		ev = domain.ReleasePublished{Release: rel, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}
	case "updated":
		ev = domain.ReleaseUpdated{Release: rel, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}
	case "deleted":
		ev = domain.ReleaseDeleted{Release: rel, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}
	case "unpublished":
		ev = domain.ReleaseUnpublished{Release: rel, At: at, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt}
	}
	r.bus.Publish(ctx, ev)
}

// CreateRelease creates a release, optionally creating its tag when publishing.
func (r *Releases) CreateRelease(ctx context.Context, p domain.Principal, name domain.RepoName, params ports.CreateReleaseParams) (domain.Release, error) {
	repo, access, err := r.writable(ctx, p, name)
	if err != nil {
		return domain.Release{}, err
	}
	if !params.Draft {
		if err = access.full("publish a release"); err != nil {
			return domain.Release{}, err
		}
	}
	rel := domain.Release{Repo: name, Draft: params.Draft, Prerelease: params.Prerelease, MakeLatest: params.MakeLatest, Author: domain.AuthorName(p), CreatedAt: r.clock.Now(), UpdatedAt: r.clock.Now()}
	if rel.Tag, err = domain.ParseReleaseTag(params.Tag); err != nil {
		return rel, err
	}
	if rel.Title, err = domain.ParseReleaseTitle(params.Title); err != nil {
		return rel, err
	}
	if rel.Notes, err = domain.ParseReleaseNotes(params.Notes); err != nil {
		return rel, err
	}
	if _, err = r.store.GetReleaseByTag(ctx, repo.ID, rel.Tag); err == nil {
		return rel, r.stillAuthorized(ctx, name, repo.ID, domain.ErrAlreadyExists)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return rel, err
	}
	if err = r.bind(ctx, p, repo.ID, &rel, params.TargetCommitish, true); err != nil {
		return rel, err
	}
	if rel.Draft {
		rel.MakeLatest = false
	} else {
		rel.PublishedAt = r.clock.Now()
		rel.EverPublished = true
	}
	rel.ID, err = r.store.NextReleaseID(ctx)
	if err != nil {
		return rel, err
	}
	err = r.updateReleases(ctx, repo, func(w *ports.ReleaseWrite) error {
		if err := r.pin(ctx, w, rel); err != nil {
			return err
		}
		w.PutReleases = append(w.PutReleases, rel)
		return nil
	})
	if err != nil {
		return domain.Release{}, err
	}
	if !rel.Draft {
		r.emit(ctx, repo, rel, "published")
	}
	return r.store.GetRelease(ctx, repo.ID, rel.ID)
}

// GetRelease resolves a visible release by exactly one selector.
func (r *Releases) GetRelease(ctx context.Context, p domain.Principal, name domain.RepoName, ref ports.ReleaseRef) (domain.Release, error) {
	_, rel, err := r.visibleRelease(ctx, p, name, ref)
	return rel, err
}

// visibleRelease is GetRelease that also returns the repository it read: the
// reads that follow go by its ID.
func (r *Releases) visibleRelease(ctx context.Context, p domain.Principal, name domain.RepoName, ref ports.ReleaseRef) (domain.Repo, domain.Release, error) {
	repo, err := r.readable(ctx, p, name)
	if err != nil {
		return domain.Repo{}, domain.Release{}, err
	}
	n := 0
	if ref.ID != 0 {
		n++
	}
	if ref.Tag != "" {
		n++
	}
	if ref.Latest {
		n++
	}
	if n != 1 {
		return repo, domain.Release{}, domain.ErrInvalid
	}
	var rel domain.Release
	switch {
	case ref.ID != 0:
		rel, err = r.store.GetRelease(ctx, repo.ID, ref.ID)
	case ref.Tag != "":
		rel, err = r.store.GetReleaseByTag(ctx, repo.ID, ref.Tag)
	default:
		rel, err = r.store.GetLatestRelease(ctx, repo.ID)
	}
	if err == nil && rel.Draft && !releaseWriter(p, repo) {
		err = domain.ErrNotFound
	}
	return repo, rel, err
}

// ListReleases lists visible releases newest first, with an ID cursor.
func (r *Releases) ListReleases(ctx context.Context, p domain.Principal, name domain.RepoName, size int, token string) (ports.ReleasePage, error) {
	var out ports.ReleasePage
	repo, err := r.readable(ctx, p, name)
	if err != nil {
		return out, err
	}
	if size == 0 {
		size = 30
	}
	n, err := pageSize(size)
	if err != nil {
		return out, err
	}
	var cursor int64
	if token != "" {
		cursor, err = strconv.ParseInt(token, 10, 64)
		if err != nil || cursor <= 0 {
			return out, domain.ErrInvalidPageToken
		}
	}
	all, err := r.store.ListReleases(ctx, repo.ID)
	if err != nil {
		return out, err
	}
	slices.SortFunc(all, func(a, b domain.Release) int {
		if c := b.CreatedAt.Compare(a.CreatedAt); c != 0 {
			return c
		}
		if a.ID > b.ID {
			return -1
		}
		if a.ID < b.ID {
			return 1
		}
		return 0
	})
	start := token == ""
	writer := releaseWriter(p, repo)
	for _, rel := range all {
		if rel.Draft && !writer {
			continue // a hidden draft is not even a valid cursor
		}
		if !start {
			if rel.ID == cursor {
				start = true
			}
			continue
		}
		if len(out.Releases) == n {
			out.NextPageToken = strconv.FormatInt(out.Releases[n-1].ID, 10)
			break
		}
		out.Releases = append(out.Releases, rel)
	}
	if !start {
		return out, domain.ErrInvalidPageToken
	}
	return out, nil
}

// UpdateRelease changes only fields whose pointers are non-nil.
func (r *Releases) UpdateRelease(ctx context.Context, p domain.Principal, name domain.RepoName, id int64, params ports.UpdateReleaseParams) (domain.Release, error) {
	repo, access, err := r.writable(ctx, p, name)
	if err != nil {
		return domain.Release{}, err
	}
	var rel domain.Release
	kind := "updated"
	err = r.updateReleases(ctx, repo, func(w *ports.ReleaseWrite) error {
		var err error
		rel, err = r.store.GetRelease(ctx, repo.ID, id)
		if err != nil {
			return err
		}
		wasDraft, oldTag := rel.Draft, rel.Tag
		if err = access.draft(rel); err != nil {
			return err
		}
		if params.Tag != nil {
			rel.Tag, err = domain.ParseReleaseTag(*params.Tag)
			if err != nil {
				return err
			}
		}
		if params.Title != nil {
			rel.Title, err = domain.ParseReleaseTitle(*params.Title)
			if err != nil {
				return err
			}
		}
		if params.Notes != nil {
			rel.Notes, err = domain.ParseReleaseNotes(*params.Notes)
			if err != nil {
				return err
			}
		}
		if params.Draft != nil {
			rel.Draft = *params.Draft
		}
		if err = access.draft(rel); err != nil {
			return err
		}
		if params.Prerelease != nil {
			rel.Prerelease = *params.Prerelease
		}
		if params.MakeLatest != nil {
			rel.MakeLatest = *params.MakeLatest
		}
		// A draft keeps its stored target unless this call names one or renames the tag.
		target, given := "", params.TargetCommitish != nil
		if given {
			target = *params.TargetCommitish
		} else if wasDraft && rel.Tag == oldTag {
			target = rel.TargetCommitish
		}
		if err = r.bind(ctx, p, repo.ID, &rel, target, given); err != nil {
			return err
		}
		kind = "updated"
		if rel.Draft {
			rel.PublishedAt = time.Time{}
			rel.MakeLatest = false
		} else if wasDraft {
			rel.PublishedAt = r.clock.Now()
			kind = "published"
		}
		if !rel.Draft {
			rel.EverPublished = true
		}
		rel.UpdatedAt = r.clock.Now()
		if err = r.pin(ctx, w, rel); err != nil {
			return err
		}
		w.PutReleases = append(w.PutReleases, rel)
		return nil
	})
	if err != nil {
		return domain.Release{}, err
	}
	r.emit(ctx, repo, rel, kind)
	return r.store.GetRelease(ctx, repo.ID, id)
}

// DeleteRelease removes metadata first, then its contents.
func (r *Releases) DeleteRelease(ctx context.Context, p domain.Principal, name domain.RepoName, id int64) error {
	repo, access, err := r.writable(ctx, p, name)
	if err != nil {
		return err
	}
	if err = access.full("delete a release"); err != nil {
		return err
	}
	var rel domain.Release
	var assets []domain.ReleaseAsset
	err = r.updateReleases(ctx, repo, func(w *ports.ReleaseWrite) error {
		var err error
		rel, err = r.store.GetRelease(ctx, repo.ID, id)
		if err != nil {
			return err
		}
		assets, err = r.store.ListAssets(ctx, repo.ID, id)
		if err != nil {
			return err
		}
		w.DeleteReleases = []domain.Release{rel}
		w.DeleteAssets = assets
		for _, a := range assets {
			w.Used -= a.Charged
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.removeAssetBlobs(context.WithoutCancel(ctx), assets)
	r.emit(ctx, repo, rel, "deleted")
	return nil
}

// OnRefsMoved unpublishes releases of deleted tags; recreated tags stay drafts.
// Every write is pinned to id, the repository that was pushed: a repository
// created again under name since then keeps its releases.
func (r *Releases) OnRefsMoved(ctx context.Context, name domain.RepoName, id domain.RepoID, updates []domain.RefUpdate) {
	if id == "" {
		return // the pushed repository is unknown: deleted, or its record failed
	}
	var repo domain.Repo
	for _, u := range updates {
		if !strings.HasPrefix(u.Ref, "refs/tags/") || u.New != domain.ZeroOID {
			continue
		}
		if repo.ID == "" {
			var err error
			if repo, err = r.authorizedRepo(ctx, name, id); err != nil {
				if !errors.Is(err, domain.ErrNotFound) {
					ctxLog(ctx).Error().Err(err).Msg("unpublish release after tag deletion")
				}
				return
			}
		}
		var changed bool
		var rel domain.Release
		err := r.updateReleases(ctx, repo, func(w *ports.ReleaseWrite) error {
			changed = false
			var err error
			rel, err = r.store.GetReleaseByTag(ctx, repo.ID, strings.TrimPrefix(u.Ref, "refs/tags/"))
			if err != nil {
				return err
			}
			if rel.Draft && rel.TargetCommitish == "" {
				return nil
			}
			// The target is cleared so publishing never silently recreates the tag.
			changed = !rel.Draft
			rel.TargetCommitish = ""
			rel.Draft = true
			rel.MakeLatest = false
			rel.PublishedAt = time.Time{}
			rel.UpdatedAt = r.clock.Now()
			w.PutReleases = []domain.Release{rel}
			return nil
		})
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			ctxLog(ctx).Error().Err(err).Msg("unpublish release after tag deletion")
			continue
		}
		if changed {
			r.emit(ctx, repo, rel, "unpublished")
		}
	}
}

// AssetsOf snapshots the assets of the repository of ID id before its
// metadata is removed. A repository created again under its name is another
// ID: its assets are not listed.
func (r *Releases) AssetsOf(ctx context.Context, id domain.RepoID) ([]domain.ReleaseAsset, error) {
	all, err := r.store.AllAssets(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(all, func(a domain.ReleaseAsset) bool { return a.RepoID != id }), nil
}

// OnRepoDeleted removes contents after repository metadata has been deleted.
func (r *Releases) OnRepoDeleted(ctx context.Context, _ domain.RepoName, assets []domain.ReleaseAsset) {
	r.removeAssetBlobs(ctx, assets)
}
func (r *Releases) removeAssetBlobs(ctx context.Context, assets []domain.ReleaseAsset) {
	for _, a := range assets {
		if a.MultipartID != "" {
			if err := r.blobs.AbortMultipart(ctx, a.BlobKey(), a.MultipartID); err != nil {
				ctxLog(ctx).Error().Err(err).Int64("asset", a.ID).Msg("abort release asset multipart")
			}
		}
		if err := r.blobs.Delete(ctx, a.BlobKey()); err != nil {
			ctxLog(ctx).Error().Err(err).Int64("asset", a.ID).Msg("remove release asset blob")
		}
	}
}
