// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// WithAutoMerge installs the asynchronous evaluator before serving requests.
func (m *MergeRequests) WithAutoMerge(t ports.AutoMergeTrigger) *MergeRequests {
	m.autoMerge = t
	return m
}

// EnableAutoMerge records the actor and the head the caller saw, which must be
// the current head of the source branch; re-enabling replaces the
// previous intent rather than preserving an older actor's authority.
func (m *MergeRequests) EnableAutoMerge(ctx context.Context, p domain.Principal, name domain.RepoName, number int64, params ports.EnableAutoMergeParams) (domain.MergeRequest, error) {
	authorized, err := m.writable(ctx, p, name, domain.ScopeMRMerge)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	if m.checks == nil {
		return domain.MergeRequest{}, fmt.Errorf("%w: this server has no CI", domain.ErrPreconditionFailed)
	}
	mode := params.Mode
	if mode == "" {
		mode = domain.MergeModeFastForward
	}
	var v domain.Violations
	if _, err := domain.ParseMergeMode(mode.String()); err != nil {
		v.Add("mode", "is not a merge mode")
	}
	if params.HeadID.IsZero() {
		v.Add("head_id", "is required")
	}
	if err := v.Err(); err != nil {
		return domain.MergeRequest{}, err
	}
	unlock, err := m.lockRepo(ctx, authorized.ID)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	defer unlock()
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, authorized.ID, number)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		if err := checkExpectedTarget(mr, params.ExpectedTarget); err != nil {
			return domain.MergeRequest{}, err
		}
		if !mr.IsOpen() {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
		}
		if mr.IsDraft() {
			return domain.MergeRequest{}, fmt.Errorf("%w: !%d is a draft: mark it ready for review first", domain.ErrPreconditionFailed, number)
		}
		if !p.AllowsRef("refs/heads/" + mr.Target) {
			return domain.MergeRequest{}, fmt.Errorf("%w: this token may not write %s", domain.ErrForbidden, mr.Target)
		}
		// The settings are read again under the lock, by ID: a repository
		// replaced since the authorization is domain.ErrNotFound.
		repo, err := m.meta.GetByID(ctx, authorized.ID)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		settings := repo.EffectiveSettings()
		if !settings.AllowAutoMerge {
			return domain.MergeRequest{}, fmt.Errorf("%w: auto-merge is off in %s: turn it on with `ermite repo edit --allow-auto-merge`", domain.ErrPreconditionFailed, name)
		}
		if !settings.Allows(mode) {
			return domain.MergeRequest{}, fmt.Errorf("%w: the %s merge mode is not allowed in %s", domain.ErrPreconditionFailed, mode, name)
		}
		head, err := m.branchOrZero(ctx, authorized.ID, mr.Source)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		if head.IsZero() {
			return domain.MergeRequest{}, fmt.Errorf("%w: the source branch %q no longer exists", domain.ErrPreconditionFailed, mr.Source)
		}
		if head != params.HeadID {
			return domain.MergeRequest{}, fmt.Errorf("%w: branch moved, read again: %q is at %s, not %s", domain.ErrPreconditionFailed, mr.Source, head, params.HeadID)
		}
		mr.UpdatedAt = m.clock.Now().UTC()
		mr.AutoMerge = &domain.AutoMerge{Mode: mode, HeadID: head, EnabledBy: domain.PusherOf(p), EnablerLabel: domain.AuthorName(p), EnabledAt: mr.UpdatedAt}
		if err := m.store.Update(ctx, authorized.ID, mr); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.MergeRequest{}, err
		}
		recordActivity(ctx, m.meta, repo, mr.UpdatedAt)
		m.bus.Publish(ctx, domain.MergeRequestAutoMergeEnabled{MergeRequest: mr, At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		if m.autoMerge != nil {
			m.autoMerge.OnAutoMergeEnabled(ctx, repo.ID)
		}
		return m.withHead(ctx, authorized.ID, mr)
	}
	return domain.MergeRequest{}, fmt.Errorf("enable auto-merge: %w", domain.ErrConflict)
}

// CancelAutoMerge clears an open request's intent with the same target access
// required to enable it.
func (m *MergeRequests) CancelAutoMerge(ctx context.Context, p domain.Principal, name domain.RepoName, number int64) (domain.MergeRequest, error) {
	authorized, err := m.writable(ctx, p, name, domain.ScopeMRMerge)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	unlock, err := m.lockRepo(ctx, authorized.ID)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	defer unlock()
	mr, err := m.store.Get(ctx, authorized.ID, number)
	if err != nil {
		return domain.MergeRequest{}, err
	}
	if !mr.IsOpen() {
		return domain.MergeRequest{}, fmt.Errorf("%w: !%d is %s", domain.ErrPreconditionFailed, number, mr.State)
	}
	if !p.AllowsRef("refs/heads/" + mr.Target) {
		return domain.MergeRequest{}, fmt.Errorf("%w: this token may not write %s", domain.ErrForbidden, mr.Target)
	}
	if mr.AutoMerge == nil {
		return domain.MergeRequest{}, fmt.Errorf("%w: auto-merge is not enabled", domain.ErrPreconditionFailed)
	}
	mr, err = m.cancelAutoLocked(ctx, authorized, mr, "cancelled by "+domain.AuthorName(p))
	if err != nil {
		return domain.MergeRequest{}, err
	}
	return m.withHead(ctx, authorized.ID, mr)
}

// cancelAuto takes the merge lock and only cancels the intent evaluated by the
// caller, in the repository it was read from. A concurrent re-enable, close or
// merge must not be undone.
func (m *MergeRequests) cancelAuto(ctx context.Context, repo domain.Repo, mr domain.MergeRequest, reason string) error {
	unlock, err := m.lockRepo(ctx, repo.ID)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = m.cancelAutoLocked(ctx, repo, mr, reason)
	return err
}

// cancelAutoLocked cancels the intent of expected in repo, the repository the
// caller resolved: it is not looked up again.
func (m *MergeRequests) cancelAutoLocked(ctx context.Context, repo domain.Repo, expected domain.MergeRequest, reason string) (domain.MergeRequest, error) {
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repo.ID, expected.Number)
		if err != nil {
			return domain.MergeRequest{}, err
		}
		if !mr.IsOpen() || mr.AutoMerge == nil || expected.AutoMerge == nil || *mr.AutoMerge != *expected.AutoMerge {
			return mr, nil
		}
		mr.AutoMerge, mr.UpdatedAt = nil, m.clock.Now().UTC()
		if err := m.store.Update(ctx, repo.ID, mr); errors.Is(err, domain.ErrConflict) {
			continue
		} else if err != nil {
			return domain.MergeRequest{}, err
		}
		recordActivity(ctx, m.meta, repo, mr.UpdatedAt)
		// repo was read before the lock; delivery checks canRead again.
		m.bus.Publish(ctx, domain.MergeRequestAutoMergeCancelled{MergeRequest: mr, Reason: reason, At: mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
		return mr, nil
	}
	return domain.MergeRequest{}, fmt.Errorf("cancel auto-merge: %w", domain.ErrConflict)
}
