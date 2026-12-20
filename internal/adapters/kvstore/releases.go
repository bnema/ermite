// SPDX-License-Identifier: AGPL-3.0-or-later
package kvstore

import (
	kv "bnema.dev/ermite-kv"
	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/zerowrap"
	"context"
	"errors"
	"fmt"
	"google.golang.org/protobuf/proto"
	"slices"
	"strconv"
)

// Releases implements ports.ReleaseStore over the shared metadata database.
type Releases struct{ db *kv.DB }

var _ ports.ReleaseStore = (*Releases)(nil)

// Releases returns the release metadata store.
func (s *Store) Releases() *Releases { return &Releases{db: s.db} }

// Key layout of the release metadata. <scope> is that of the repository
// (repoScope: its ID), so a rename leaves the keys where they are; the keys
// named by a global ID stay global, and name their repository by its ID.
//
//	rel/<scope>/<id:020d>                    Release
//	reltag/<scope>/<tag>                     release id: the tag index
//	relassets/<scope>/<release:020d>/<name>  asset id: the name index
//	rellatest/<scope>                        release id: the latest release
//	reluse/<scope>                           ReleaseUsage: the quota gate
//	relasset/<id:020d>                       ReleaseAsset (repo_id: the repository)
//	relseq                                   the id sequence
//
// relid/<id:020d>, the repository name of each release, is no longer written
// nor read: the re-key deletes it (rekeyDrops).
const (
	relPrefix       = "rel/"
	relTagPrefix    = "reltag/"
	relAssetsPrefix = "relassets/"
	relLatestPrefix = "rellatest/"
	relUsePrefix    = "reluse/"
	// relIDPrefix is the dropped relid/ index; see above.
	relIDPrefix    = "relid/"
	relAssetPrefix = "relasset/"
)

func relKey(sc repoScope, id int64) []byte {
	return []byte(sc.prefix(relPrefix) + fmt.Sprintf(idFormat, id))
}
func relTagKey(sc repoScope, tag string) []byte {
	return []byte(sc.prefix(relTagPrefix) + tag)
}
func relAssetKey(id int64) []byte { return []byte(relAssetPrefix + fmt.Sprintf(idFormat, id)) }
func relNamePrefix(sc repoScope, id int64) string {
	return sc.prefix(relAssetsPrefix) + fmt.Sprintf(idFormat, id) + "/"
}
func relNameKey(sc repoScope, releaseID int64, name string) []byte {
	return []byte(relNamePrefix(sc, releaseID) + name)
}
func relLatestKey(sc repoScope) []byte { return sc.key(relLatestPrefix) }
func relUseKey(sc repoScope) []byte    { return sc.key(relUsePrefix) }

// GetLatestRelease resolves the index and release of the repository of ID id
// from the same snapshot.
func (c *Releases) GetLatestRelease(ctx context.Context, id domain.RepoID) (domain.Release, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, found, err := liveScope(ctx, snap, id)
	if err != nil {
		return domain.Release{}, err
	}
	if !found {
		return domain.Release{}, domain.ErrNotFound
	}
	item, ok := snap.Get(ctx, relLatestKey(sc))
	if !ok {
		return domain.Release{}, domain.ErrNotFound
	}
	relID, err := strconv.ParseInt(string(item.Value), 10, 64)
	if err != nil {
		return domain.Release{}, err
	}
	item, ok = snap.Get(ctx, relKey(sc, relID))
	if !ok {
		return domain.Release{}, domain.ErrNotFound
	}
	return decodeRelease(item, repo)
}
func encodeRelease(r domain.Release) []byte {
	return mustMarshal(&storagepb.Release{
		Id:              r.ID,
		Repo:            r.Repo.String(),
		Tag:             r.Tag,
		Title:           r.Title,
		Notes:           r.Notes,
		Draft:           r.Draft,
		Prerelease:      r.Prerelease,
		MakeLatest:      r.MakeLatest,
		TargetCommitish: r.TargetCommitish,
		Author:          r.Author,
		CreatedAt:       encodeTime(r.CreatedAt),
		PublishedAt:     encodeTime(r.PublishedAt),
		UpdatedAt:       encodeTime(r.UpdatedAt),
		EverPublished:   r.EverPublished,
	})
}
func decodeRelease(item kv.Item, repo domain.RepoName) (domain.Release, error) {
	var pb storagepb.Release
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.Release{}, err
	}
	return domain.Release{Version: item.Version,
		ID:              pb.GetId(),
		Repo:            repo,
		Tag:             pb.GetTag(),
		Title:           pb.GetTitle(),
		Notes:           pb.GetNotes(),
		Draft:           pb.GetDraft(),
		Prerelease:      pb.GetPrerelease(),
		MakeLatest:      pb.GetMakeLatest(),
		TargetCommitish: pb.GetTargetCommitish(),
		Author:          pb.GetAuthor(),
		CreatedAt:       decodeTime(pb.GetCreatedAt()),
		PublishedAt:     decodeTime(pb.GetPublishedAt()),
		UpdatedAt:       decodeTime(pb.GetUpdatedAt()),
		EverPublished:   pb.GetEverPublished(),
	}, nil
}

// encodeReleaseAsset encodes the asset of the repository with ID repoID,
// which readers name it by; the name of r is stored too, but not read.
func encodeReleaseAsset(r domain.ReleaseAsset, repoID domain.RepoID) []byte {
	return mustMarshal(&storagepb.ReleaseAsset{
		Id:          r.ID,
		ReleaseId:   r.ReleaseID,
		Repo:        r.Repo.String(),
		RepoId:      string(repoID),
		Name:        r.Name,
		Label:       r.Label,
		ContentType: r.ContentType,
		Size:        r.Size,
		Digest:      r.Digest,
		State:       string(r.State),
		Uploader:    r.Uploader,
		Charged:     r.Charged,
		MultipartId: r.MultipartID,
		CreatedAt:   encodeTime(r.CreatedAt),
		UpdatedAt:   encodeTime(r.UpdatedAt),
	})
}

// decodeReleaseAsset decodes an asset, with the ID of its repository, and
// names that repository by its current name (names). An asset whose
// repository no longer exists is domain.ErrNotFound.
func decodeReleaseAsset(ctx context.Context, names *scopeNames, item kv.Item) (domain.ReleaseAsset, error) {
	a, repoID, err := decodeReleaseAssetRecord(item)
	if err != nil {
		return domain.ReleaseAsset{}, err
	}
	if a.Repo, err = names.of(ctx, repoID); err != nil {
		return domain.ReleaseAsset{}, err
	}
	a.RepoID = repoID
	return a, nil
}

// decodeReleaseAssetRecord decodes an asset without naming its repository:
// its Repo is left empty, and the ID of its repository is returned.
func decodeReleaseAssetRecord(item kv.Item) (domain.ReleaseAsset, domain.RepoID, error) {
	var pb storagepb.ReleaseAsset
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return domain.ReleaseAsset{}, "", err
	}
	return domain.ReleaseAsset{Version: item.Version,
		ID:          pb.GetId(),
		ReleaseID:   pb.GetReleaseId(),
		Name:        pb.GetName(),
		Label:       pb.GetLabel(),
		ContentType: pb.GetContentType(),
		Size:        pb.GetSize(),
		Digest:      pb.GetDigest(),
		State:       domain.ReleaseAssetState(pb.GetState()),
		Uploader:    pb.GetUploader(),
		Charged:     pb.GetCharged(),
		MultipartID: pb.GetMultipartId(),
		CreatedAt:   decodeTime(pb.GetCreatedAt()),
		UpdatedAt:   decodeTime(pb.GetUpdatedAt()),
	}, domain.RepoID(pb.GetRepoId()), nil
}

// NextReleaseID allocates a global monotonically increasing id.
func (c *Releases) NextReleaseID(ctx context.Context) (int64, error) {
	for range artifactIDTries {
		last, item, ok, err := (&CI{db: c.db}).readSeq(ctx, []byte("relseq"))
		if err != nil {
			return 0, err
		}
		var b kv.Batch
		stageSeq(&b, []byte("relseq"), item, ok, last+1)
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return 0, err
		}
		return last + 1, nil
	}
	return 0, domain.ErrConflict
}

// ReleaseUsage reads the quota gate of the repository of ID id; a repository
// that does not exist has used nothing.
func (c *Releases) ReleaseUsage(ctx context.Context, id domain.RepoID) (int64, uint64, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, found, err := liveScope(ctx, snap, id)
	if err != nil || !found {
		return 0, 0, err
	}
	item, ok := snap.Get(ctx, relUseKey(sc))
	if !ok {
		return 0, 0, nil
	}
	var pb storagepb.ReleaseUsage
	if err := proto.Unmarshal(item.Value, &pb); err != nil {
		return 0, 0, err
	}
	return pb.GetUsed(), item.Version, nil
}

// GetRelease reads the release relID of the repository of ID id.
func (c *Releases) GetRelease(ctx context.Context, id domain.RepoID, relID int64) (domain.Release, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, found, err := liveScope(ctx, snap, id)
	if err != nil {
		return domain.Release{}, err
	}
	if !found {
		return domain.Release{}, domain.ErrNotFound
	}
	item, ok := snap.Get(ctx, relKey(sc, relID))
	if !ok {
		return domain.Release{}, domain.ErrNotFound
	}
	return decodeRelease(item, repo)
}

// GetReleaseByTag resolves a tag of the repository of ID id.
func (c *Releases) GetReleaseByTag(ctx context.Context, id domain.RepoID, tag string) (domain.Release, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, found, err := liveScope(ctx, snap, id)
	if err != nil {
		return domain.Release{}, err
	}
	if !found {
		return domain.Release{}, domain.ErrNotFound
	}
	idx, ok := snap.Get(ctx, relTagKey(sc, tag))
	if !ok {
		return domain.Release{}, domain.ErrNotFound
	}
	relID, err := strconv.ParseInt(string(idx.Value), 10, 64)
	if err != nil {
		return domain.Release{}, err
	}
	item, ok := snap.Get(ctx, relKey(sc, relID))
	if !ok {
		return domain.Release{}, domain.ErrNotFound
	}
	return decodeRelease(item, repo)
}

// ListReleases returns all releases of the repository of ID id by descending
// id; none for a repository that does not exist.
func (c *Releases) ListReleases(ctx context.Context, id domain.RepoID) ([]domain.Release, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, found, err := liveScope(ctx, snap, id)
	if err != nil || !found {
		return nil, err
	}
	var out []domain.Release
	for _, item := range snap.Prefix(ctx, []byte(sc.prefix(relPrefix))) {
		r, err := decodeRelease(item, repo)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	slices.Reverse(out)
	return out, nil
}

// GetAsset reads asset metadata in every state. An asset whose repository no
// longer exists is domain.ErrNotFound.
func (c *Releases) GetAsset(ctx context.Context, id int64) (domain.ReleaseAsset, error) {
	snap := c.db.Snapshot(ctx)
	item, ok := snap.Get(ctx, relAssetKey(id))
	if !ok {
		return domain.ReleaseAsset{}, domain.ErrNotFound
	}
	return decodeReleaseAsset(ctx, newScopeNames(snap), item)
}

// GetAssetByName resolves the unique name index of the repository of ID id.
func (c *Releases) GetAssetByName(ctx context.Context, id domain.RepoID, releaseID int64, name string) (domain.ReleaseAsset, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, found, err := liveScope(ctx, snap, id)
	if err != nil {
		return domain.ReleaseAsset{}, err
	}
	if !found {
		return domain.ReleaseAsset{}, domain.ErrNotFound
	}
	idx, ok := snap.Get(ctx, relNameKey(sc, releaseID, name))
	if !ok {
		return domain.ReleaseAsset{}, domain.ErrNotFound
	}
	assetID, err := strconv.ParseInt(string(idx.Value), 10, 64)
	if err != nil {
		return domain.ReleaseAsset{}, err
	}
	item, ok := snap.Get(ctx, relAssetKey(assetID))
	if !ok {
		return domain.ReleaseAsset{}, domain.ErrNotFound
	}
	return decodeReleaseAsset(ctx, newScopeNames(snap), item)
}

// ListAssets returns every state of the assets of release releaseID of the
// repository of ID id, in name order.
func (c *Releases) ListAssets(ctx context.Context, id domain.RepoID, releaseID int64) ([]domain.ReleaseAsset, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, found, err := liveScope(ctx, snap, id)
	if err != nil || !found {
		return nil, err
	}
	var out []domain.ReleaseAsset
	names := newScopeNames(snap)
	for _, idx := range snap.Prefix(ctx, []byte(relNamePrefix(sc, releaseID))) {
		assetID, err := strconv.ParseInt(string(idx.Value), 10, 64)
		if err != nil {
			return nil, err
		}
		item, ok := snap.Get(ctx, relAssetKey(assetID))
		if !ok {
			return nil, domain.ErrNotFound
		}
		a, err := decodeReleaseAsset(ctx, names, item)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// AllAssets returns every asset for garbage collection, each named by the
// current name of its repository. The assets of a repository that no longer
// exists are skipped: no repository reads them.
func (c *Releases) AllAssets(ctx context.Context) ([]domain.ReleaseAsset, error) {
	var out []domain.ReleaseAsset
	snap := c.db.Snapshot(ctx)
	names := newScopeNames(snap)
	for _, item := range snap.Prefix(ctx, []byte(relAssetPrefix)) {
		a, err := decodeReleaseAsset(ctx, names, item)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// ApplyReleases atomically changes metadata and its quota gate. The keys are
// named by the scope of the repository record read from the same snapshot as
// the indexes, and the batch guards that record. The record must have the ID
// w.RepoID (required): a repository of another ID under the name, or none,
// fails with domain.ErrNotFound, a terminal error, so that a write authorized
// on a repository never lands on the one created again under its name. A
// repository deleted, or created again, after that read fails the batch with
// domain.ErrConflict, and the caller's next attempt finds the other ID. It is
// not retried here: the usage version of the write was read by the caller.
//
//hexcheck:ignore suspicious-business-logic-in-adapter enforces storage version preconditions and unique secondary indexes, not release policy
func (c *Releases) ApplyReleases(ctx context.Context, w ports.ReleaseWrite) error {
	log := zerowrap.FromCtx(ctx)
	if w.RepoID == "" {
		return fmt.Errorf("%w: release write of %s names no repository ID", domain.ErrInvalid, w.Repo)
	}
	snap := c.db.Snapshot(ctx)
	sc, repoItem, err := repoScopeOf(ctx, snap, w.Repo)
	if err != nil {
		return err
	}
	// A replaced repository, or one being deleted, answers the plain
	// domain.ErrNotFound of a missing one; the detail is logged.
	if sc != scopeOf(w.RepoID) {
		log.Debug().Str("repo", w.Repo.String()).Msg("release write: repository replaced")
		return domain.ErrNotFound
	}
	if repoFenced(ctx, snap, sc) {
		log.Debug().Str("repo", w.Repo.String()).Msg("release write: repository being deleted")
		return domain.ErrNotFound
	}
	var b kv.Batch
	guardRepoItem(&b, w.Repo, sc, repoItem)
	if w.UsageVersion == 0 {
		b.RequireAbsent(relUseKey(sc))
	} else {
		b.RequireVersion(relUseKey(sc), w.UsageVersion)
	}
	b.Put(relUseKey(sc), mustMarshal(&storagepb.ReleaseUsage{Used: w.Used}))
	if w.SetLatest {
		if w.LatestID > 0 {
			b.Put(relLatestKey(sc), []byte(strconv.FormatInt(w.LatestID, 10)))
		} else {
			b.Delete(relLatestKey(sc))
		}
	}
	for _, r := range w.DeleteReleases {
		if r.Repo != w.Repo || r.Version == 0 {
			return domain.ErrInvalid
		}
		b.RequireVersion(relKey(sc, r.ID), r.Version)
		b.Delete(relKey(sc, r.ID))
		b.Delete(relTagKey(sc, r.Tag))
	}
	freedNames := map[string]bool{}
	for _, r := range w.DeleteAssets {
		if r.Repo != w.Repo || r.Version == 0 {
			return domain.ErrInvalid
		}
		// The global record names its repository by ID: the name index
		// removed is that of the stored record, never one the caller names.
		old, ok := snap.Get(ctx, relAssetKey(r.ID))
		if !ok || old.Version != r.Version {
			return domain.ErrConflict
		}
		stored, storedID, err := decodeReleaseAssetRecord(old)
		if err != nil {
			return err
		}
		if storedID != w.RepoID {
			return domain.ErrInvalid // an asset id of another repository
		}
		b.RequireVersion(relAssetKey(r.ID), r.Version)
		b.Delete(relAssetKey(r.ID))
		b.Delete(relNameKey(sc, stored.ReleaseID, stored.Name))
		freedNames[string(relNameKey(sc, stored.ReleaseID, stored.Name))] = true
	}
	seenReleases := map[string]int64{}
	for _, r := range w.PutReleases {
		if r.Repo != w.Repo || r.ID < 1 {
			return domain.ErrInvalid
		}
		idxKey := relTagKey(sc, r.Tag)
		if id, ok := seenReleases[string(idxKey)]; ok && id != r.ID {
			return domain.ErrAlreadyExists
		}
		seenReleases[string(idxKey)] = r.ID
		if item, ok := snap.Get(ctx, idxKey); ok && string(item.Value) != fmt.Sprintf(idFormat, r.ID) {
			removed := false
			for _, d := range w.DeleteReleases {
				if string(relTagKey(sc, d.Tag)) == string(idxKey) {
					removed = true
				}
			}
			if !removed {
				return domain.ErrAlreadyExists
			}
		}
		if old, ok := snap.Get(ctx, relKey(sc, r.ID)); ok {
			previous, err := decodeRelease(old, w.Repo)
			if err != nil {
				return err
			}
			oldKey := relTagKey(sc, previous.Tag)
			if string(oldKey) != string(idxKey) {
				b.Delete(oldKey)
			}
		}
		stage(&b, relKey(sc, r.ID), encodeRelease(r), r.Version)
		b.Put(idxKey, []byte(fmt.Sprintf(idFormat, r.ID)))
	}
	seenAssets := map[string]int64{}
	for _, r := range w.PutAssets {
		if r.Repo != w.Repo || r.ID < 1 {
			return domain.ErrInvalid
		}
		idxKey := relNameKey(sc, r.ReleaseID, r.Name)
		if id, ok := seenAssets[string(idxKey)]; ok && id != r.ID {
			return domain.ErrAlreadyExists
		}
		seenAssets[string(idxKey)] = r.ID
		if item, ok := snap.Get(ctx, idxKey); ok && string(item.Value) != fmt.Sprintf(idFormat, r.ID) && !freedNames[string(idxKey)] {
			return domain.ErrAlreadyExists
		}
		if old, ok := snap.Get(ctx, relAssetKey(r.ID)); ok {
			previous, previousID, err := decodeReleaseAssetRecord(old)
			if err != nil {
				return err
			}
			if previousID != w.RepoID {
				return domain.ErrInvalid // an asset id of another repository
			}
			oldKey := relNameKey(sc, previous.ReleaseID, previous.Name)
			if string(oldKey) != string(idxKey) {
				b.Delete(oldKey)
			}
		}
		stage(&b, relAssetKey(r.ID), encodeReleaseAsset(r, w.RepoID), r.Version)
		b.Put(idxKey, []byte(fmt.Sprintf(idFormat, r.ID)))
	}
	_, err = c.db.Apply(ctx, &b)
	if errors.Is(err, kv.ErrConflict) {
		return domain.ErrConflict
	}
	if err != nil {
		return fmt.Errorf("write releases: %w", err)
	}
	log.Debug().Str("repo", w.Repo.String()).Msg("release metadata updated")
	return nil
}

// releaseAssetOf reports whether the relasset/ record belongs to the
// repository of scope sc, by the ID it stores, for Delete (repoDataScans).
func releaseAssetOf(item kv.Item, sc repoScope) bool {
	_, id, err := decodeReleaseAssetRecord(item)
	return err == nil && id != "" && scopeOf(id) == sc
}
