// SPDX-License-Identifier: AGPL-3.0-or-later

package ports

import (
	"bnema.dev/ermite/internal/domain"
	"context"
	"crypto/ed25519"
	"time"
)

// MirrorStore keeps the mirror configuration, state and snapshots (kvstore implements it).
type MirrorStore interface {
	GetGlobal(ctx context.Context) (domain.MirrorGlobalConfig, error) // zero value, nil error when unset
	PutGlobal(ctx context.Context, g domain.MirrorGlobalConfig) error
	// GetRepoConfig, GetStatus and GetSnapshot read the record of the
	// repository of ID id, named by its current name: domain.ErrNotFound when
	// there is none or no repository has that ID (deleted, even when another
	// one took its name, or being deleted).
	GetRepoConfig(ctx context.Context, id domain.RepoID) (domain.MirrorRepoConfig, error)
	// PutRepoConfig, DeleteRepoConfig, PutStatus and PutSnapshot write for the
	// repository repo of ID id, read earlier (the authorization or the sync
	// job): ErrNotFound when it is gone or the name names another repository.
	// A value naming another repository than repo is ErrInvalid.
	PutRepoConfig(ctx context.Context, repo domain.RepoName, id domain.RepoID, c domain.MirrorRepoConfig) error
	DeleteRepoConfig(ctx context.Context, repo domain.RepoName, id domain.RepoID) error // a missing config is not an error
	ListRepoConfigs(ctx context.Context) ([]domain.MirrorRepoConfig, error)             // by repo name; with ListStatus, what ListStatus of the service reads
	GetStatus(ctx context.Context, id domain.RepoID) (domain.MirrorStatus, error)
	PutStatus(ctx context.Context, repo domain.RepoName, id domain.RepoID, s domain.MirrorStatus) error
	ListStatus(ctx context.Context) ([]domain.MirrorStatus, error) // stored statuses only
	GetSnapshot(ctx context.Context, id domain.RepoID) (domain.MirrorSnapshot, error)
	PutSnapshot(ctx context.Context, repo domain.RepoName, id domain.RepoID, s domain.MirrorSnapshot) error
}

// MirrorKeyStore keeps the sealed seed of the mirror key. The use case seals/opens it with
// SecretSealer (AAD domain.MirrorKeyPath), as OIDC does.
type MirrorKeyStore interface {
	// GetMirrorKey returns the sealed seed and its creation time, or ErrNotFound.
	GetMirrorKey(ctx context.Context) (sealed []byte, createdAt time.Time, err error)
	// PutMirrorKey replaces the key; ifAbsent makes it fail with ErrAlreadyExists when one exists.
	PutMirrorKey(ctx context.Context, sealed []byte, createdAt time.Time, ifAbsent bool) error
}

// MirrorPush is one push request to the transport.
type MirrorPush struct {
	Repo       domain.RepoID // the repository pushed from
	URL        string
	Refspecs   []string           // "<ref>:<ref>", no "+", from domain.MirrorRefspecs
	PrivateKey ed25519.PrivateKey // written to a 0600 file for the duration of the push
}
type MirrorRefStatus string

const (
	MirrorRefOK       MirrorRefStatus = "ok"         // porcelain ' ' or '*'
	MirrorRefUpToDate MirrorRefStatus = "up_to_date" // '='
	MirrorRefRejected MirrorRefStatus = "rejected"   // '!'
)

type MirrorRefOutcome struct {
	Ref    string
	Status MirrorRefStatus
	Reason string
}
type MirrorPushResult struct {
	Refs     []MirrorRefOutcome
	Duration time.Duration
}

// MirrorPusher runs `git push --porcelain` (gitpush implements it). A failed push returns a
// *domain.MirrorError (classified); ctx cancellation is returned as is. A result with a rejected
// ref and err == nil never happens: a rejection is a MirrorError of class diverged.
type MirrorPusher interface {
	Push(ctx context.Context, req MirrorPush) (MirrorPushResult, error)
}

// MirrorTrigger is what Pushes.Record tells the mirrors. *usecase.Mirrors implements it.
type MirrorTrigger interface {
	OnPush(ctx context.Context, id domain.RepoID, updates []domain.RefUpdate) // never blocks; id: the repository pushed
}

// MirrorWarner is what the post-receive hook and the web ask. *usecase.Mirrors implements it.
type MirrorWarner interface {
	// Warning is non-empty when the mirror of the repository of ID id is failing or paused
	// ("mirror to github.com:x/y is paused: <reason>") and p has repo:admin on it: the remote
	// and the reason are for admins only. An unknown ID gives "".
	Warning(ctx context.Context, p domain.Principal, id domain.RepoID) string
	// Badge is the state and reason for a viewer: reason is "" unless p may administer the repository.
	Badge(ctx context.Context, p domain.Principal, repo domain.RepoName) (domain.MirrorState, string)
}
type MirrorSyncResult struct {
	Repo   domain.RepoName
	Status domain.MirrorStatus
	Queued bool
	NoOp   bool
	Err    error // SyncAll only: why this repository failed; the other repositories still ran
}

// MirrorKeyRotation is the outcome of RotateKey; Previous is zero when no key existed.
type MirrorKeyRotation struct {
	Key      domain.MirrorPublicKey
	Previous domain.MirrorPublicKey
}

// MirrorService is the inbound port of the API. Authorization: key show needs a non-anonymous
// principal; key rotate, global config and ListStatus need HasOwnerRights(); per-repo config and
// Sync need Allows(ScopeRepoAdmin, repo); GetStatus needs read access to the repository.
type MirrorService interface {
	ShowKey(ctx context.Context, p domain.Principal) (domain.MirrorPublicKey, error) // generates lazily
	RotateKey(ctx context.Context, p domain.Principal) (MirrorKeyRotation, error)
	GetGlobalConfig(ctx context.Context, p domain.Principal) (domain.MirrorGlobalConfig, error)
	SetGlobalConfig(ctx context.Context, p domain.Principal, patch MirrorGlobalPatch) (domain.MirrorGlobalConfig, error)
	SetRepoMirror(ctx context.Context, p domain.Principal, c domain.MirrorRepoConfig) (domain.MirrorTarget, error)
	RemoveRepoMirror(ctx context.Context, p domain.Principal, repo domain.RepoName) error
	SetRepoExcluded(ctx context.Context, p domain.Principal, repo domain.RepoName, excluded bool) (domain.MirrorTarget, error)
	GetStatus(ctx context.Context, p domain.Principal, repo domain.RepoName) (MirrorStatusView, error)
	ListStatus(ctx context.Context, p domain.Principal) ([]MirrorStatusView, error)
	Sync(ctx context.Context, p domain.Principal, repo domain.RepoName, force bool) (MirrorSyncResult, error)
	// SyncAll skips disabled mirrors and continues past failures, reported per repository in Err.
	SyncAll(ctx context.Context, p domain.Principal, force bool) ([]MirrorSyncResult, error)
}
type MirrorGlobalPatch struct {
	Enabled     *bool
	URLTemplate *string
	Cron        *string
	AllBranches *bool
}
type MirrorStatusView struct {
	Target    domain.MirrorTarget
	Status    domain.MirrorStatus
	NextRunAt time.Time
}
