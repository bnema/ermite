// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"bnema.dev/ermite/internal/domain"
	"context"
	"io"
)

// ReleaseWrite atomically changes one repository's metadata. Every write
// requires UsageVersion (zero requires absence), and each record's Version.
// Used includes both uploading and uploaded assets. RepoID is the ID of the
// repository the write was authorized on: an empty RepoID is domain.ErrInvalid,
// and a write that finds another repository under Repo (the authorized one was
// replaced) fails with domain.ErrNotFound, not domain.ErrConflict, so that it
// is never retried onto that repository.
type ReleaseWrite struct {
	Repo                        domain.RepoName
	RepoID                      domain.RepoID
	SetLatest                   bool  // false leaves the latest index unchanged
	LatestID                    int64 // zero means no eligible release when SetLatest
	Used                        int64
	UsageVersion                uint64
	PutReleases, DeleteReleases []domain.Release
	PutAssets, DeleteAssets     []domain.ReleaseAsset
}

// ReleaseStore keeps metadata, never contents. *kvstore.Releases implements it.
// The reads of one repository take its ID (id) and name the records by the
// current name of that ID; an ID no repository has (deleted, even when
// another one took its name, or being deleted) reads nothing.
type ReleaseStore interface {
	GetLatestRelease(ctx context.Context, id domain.RepoID) (domain.Release, error)
	NextReleaseID(ctx context.Context) (int64, error)
	ReleaseUsage(ctx context.Context, id domain.RepoID) (used int64, version uint64, err error)
	GetRelease(ctx context.Context, id domain.RepoID, relID int64) (domain.Release, error)
	GetReleaseByTag(ctx context.Context, id domain.RepoID, tag string) (domain.Release, error)
	ListReleases(ctx context.Context, id domain.RepoID) ([]domain.Release, error)
	GetAsset(ctx context.Context, id int64) (domain.ReleaseAsset, error)
	GetAssetByName(ctx context.Context, id domain.RepoID, releaseID int64, name string) (domain.ReleaseAsset, error)
	ListAssets(ctx context.Context, id domain.RepoID, releaseID int64) ([]domain.ReleaseAsset, error)
	AllAssets(ctx context.Context) ([]domain.ReleaseAsset, error)
	ApplyReleases(ctx context.Context, w ReleaseWrite) error
}

// ReleaseLimits defaults to domain.DefaultReleaseAssetMax (ERMITE_RELEASE_ASSET_MAX),
// domain.DefaultReleaseAssetsMax (ERMITE_RELEASE_ASSETS_MAX), and
// domain.DefaultReleaseQuota (ERMITE_RELEASE_QUOTA).
type ReleaseLimits struct{ AssetMax, AssetsMax, Quota int64 }
type CreateReleaseParams struct {
	Tag, TargetCommitish, Title, Notes string
	Draft, Prerelease, MakeLatest      bool
}
type UpdateReleaseParams struct {
	Tag, TargetCommitish, Title, Notes *string
	Draft, Prerelease, MakeLatest      *bool
}

// ReleaseRef selects exactly one of ID, Tag, Latest.
type ReleaseRef struct {
	ID     int64
	Tag    string
	Latest bool
}

// AssetRef selects ID, (Tag, Name), or (Latest, Name).
type AssetRef struct {
	ID        int64
	Tag, Name string
	Latest    bool
}
type UploadAssetParams struct {
	ReleaseID                int64
	Name, Label, ContentType string
	Size                     int64
	Replace                  bool
}
type UpdateAssetParams struct{ Name, Label *string }
type ReleaseUsage struct {
	Used   int64
	Limits ReleaseLimits
}
type AssetChunk struct {
	Asset *domain.ReleaseAsset
	Data  []byte
}
type ReleasePage struct {
	Releases      []domain.Release
	NextPageToken string
}

// ReleaseService manages releases and streams assets; *usecase.Releases implements it.
type ReleaseService interface {
	CreateRelease(ctx context.Context, p domain.Principal, repo domain.RepoName, params CreateReleaseParams) (domain.Release, error)
	GetRelease(ctx context.Context, p domain.Principal, repo domain.RepoName, ref ReleaseRef) (domain.Release, error)
	ListReleases(ctx context.Context, p domain.Principal, repo domain.RepoName, pageSize int, pageToken string) (ReleasePage, error)
	UpdateRelease(ctx context.Context, p domain.Principal, repo domain.RepoName, id int64, params UpdateReleaseParams) (domain.Release, error)
	DeleteRelease(ctx context.Context, p domain.Principal, repo domain.RepoName, id int64) error
	ListAssets(ctx context.Context, p domain.Principal, repo domain.RepoName, releaseID int64) ([]domain.ReleaseAsset, error)
	UploadAsset(ctx context.Context, p domain.Principal, repo domain.RepoName, params UploadAssetParams, body io.Reader) (domain.ReleaseAsset, error)
	UpdateAsset(ctx context.Context, p domain.Principal, repo domain.RepoName, assetID int64, params UpdateAssetParams) (domain.ReleaseAsset, error)
	DeleteAsset(ctx context.Context, p domain.Principal, repo domain.RepoName, assetID int64) error
	GetAsset(ctx context.Context, p domain.Principal, repo domain.RepoName, ref AssetRef) (domain.ReleaseAsset, error)
	// DownloadAsset sends metadata first, then chunks at most domain.CIArtifactChunk;
	// length less than zero reads to the end.
	DownloadAsset(ctx context.Context, p domain.Principal, repo domain.RepoName, ref AssetRef, offset, length int64, send func(AssetChunk) error) error
	Usage(ctx context.Context, p domain.Principal, repo domain.RepoName) (ReleaseUsage, error)
}

// ReleaseTagWriter creates lightweight tags without moving existing refs.
// *gitcli.Git implements it. An existing ref returns domain.ErrAlreadyExists.
type ReleaseTagWriter interface {
	CreateTag(ctx context.Context, repo domain.RepoID, tag string, target domain.ObjectID) error
}

// ReleaseTagTrigger handles tag deletion; *usecase.Releases implements it.
type ReleaseTagTrigger interface {
	// OnRefsMoved handles the refs a push moved in the repository of ID id,
	// named repo when it was pushed. It does nothing when id is empty or when
	// the repository now named repo has another ID.
	OnRefsMoved(ctx context.Context, repo domain.RepoName, id domain.RepoID, updates []domain.RefUpdate)
}

// ReleaseSweeper removes stale assets and blobs; *usecase.Releases implements it.
type ReleaseSweeper interface{ Sweep(ctx context.Context) }

// ReleaseRepoCleaner removes contents after metadata deletion; *usecase.Releases implements it.
type ReleaseRepoCleaner interface {
	// AssetsOf returns the assets of the repository of ID id.
	AssetsOf(ctx context.Context, id domain.RepoID) ([]domain.ReleaseAsset, error)
	OnRepoDeleted(ctx context.Context, repo domain.RepoName, assets []domain.ReleaseAsset)
}
