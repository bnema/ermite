// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
)

func (m *MergeRequests) checkNewTarget(ctx context.Context, repo domain.Repo, mr domain.MergeRequest, target string) error {
	name := repo.Name
	var v domain.Violations
	switch {
	case !validTargetBranch(target):
		v.Add("target_branch", "is not a valid branch name")
	case target == mr.Source:
		v.Add("target_branch", "must differ from source_branch")
	default:
		_, err := m.git.BranchHead(ctx, repo.ID, target)
		if errors.Is(err, domain.ErrNotFound) {
			v.Add("target_branch", fmt.Sprintf("branch %q does not exist", target))
		} else if err != nil {
			return fmt.Errorf("read branch %q of %q: %w", target, name, err)
		}
	}
	if err := v.Err(); err != nil {
		return err
	}
	open, err := m.store.ListOpen(ctx, repo.ID)
	if err != nil {
		return fmt.Errorf("list open merge requests in %q: %w", name, err)
	}
	for _, o := range open {
		if o.Number != mr.Number && o.Source == mr.Source && o.Target == target {
			return fmt.Errorf("%w: !%d already merges %s into %s", domain.ErrAlreadyExists, o.Number, mr.Source, target)
		}
	}
	return nil
}

func validTargetBranch(target string) bool {
	_, err := domain.ParseBranchName(target)
	return err == nil
}

func retarget(mr *domain.MergeRequest, target string) (cancelled bool) {
	mr.Target = target
	cancelled = mr.AutoMerge != nil
	mr.AutoMerge = nil
	return cancelled
}

type mrEdit struct {
	mr        domain.MergeRequest
	changed   []string
	cancelled bool
}

func (m *MergeRequests) notifyEdit(ctx context.Context, p domain.Principal, repo domain.Repo, r mrEdit) {
	recordActivity(ctx, m.meta, repo, r.mr.UpdatedAt)
	m.bus.Publish(ctx, domain.MergeRequestEdited{MergeRequest: r.mr, ChangedFields: r.changed, At: r.mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	if r.cancelled {
		m.bus.Publish(ctx, domain.MergeRequestAutoMergeCancelled{MergeRequest: r.mr, Reason: "retargeted", At: r.mr.UpdatedAt, RepoID: repo.ID, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	}
	if slices.Contains(r.changed, "target_branch") && m.mergeab != nil {
		m.mergeab.OnOpened(ctx, repo.ID, r.mr)
	}
	if m.links != nil {
		m.links.OnMergeRequestChanged(ctx, p, repo, r.mr.Number)
	}
}

type childPlan struct {
	open     []domain.MergeRequest
	eligible map[int64]struct{}
	skipped  []domain.MergeRequest
}

// planChildren reads the open index of the repository of ID repoID once, under
// the merge lock.
func (m *MergeRequests) planChildren(ctx context.Context, repoID domain.RepoID, parent domain.MergeRequest) (*childPlan, error) {
	open, err := m.store.ListOpen(ctx, repoID)
	if err != nil {
		return nil, fmt.Errorf("list open merge requests in %q: %w", parent.Repo, err)
	}
	plan := &childPlan{open: open, eligible: make(map[int64]struct{})}
	sources := make(map[string]struct{})
	for _, o := range open {
		if o.Number != parent.Number && o.Target == parent.Target {
			sources[o.Source] = struct{}{}
		}
	}
	for _, child := range open {
		if child.Number == parent.Number || child.Target != parent.Source {
			continue
		}
		_, duplicate := sources[child.Source]
		if child.Source == parent.Target || duplicate {
			plan.skipped = append(plan.skipped, child)
		} else {
			plan.eligible[child.Number] = struct{}{}
		}
	}
	return plan, nil
}

// retargetChildren updates the store under the merge lock, deferring notifications.
func (m *MergeRequests) retargetChildren(ctx context.Context, repoID domain.RepoID, parent domain.MergeRequest, plan *childPlan) []mrEdit {
	if plan == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	log := zerowrap.FromCtx(ctx).With().Str("repo", parent.Repo.String()).Int64("parent", parent.Number).Logger()
	for _, child := range plan.skipped {
		reason := "duplicate open merge request"
		if child.Source == parent.Target {
			reason = "target would equal source"
		}
		log.Info().Int64("number", child.Number).Str("reason", reason).Msg("merge request kept on a merged branch")
	}
	var updated []mrEdit
	for _, child := range plan.open {
		if _, ok := plan.eligible[child.Number]; !ok {
			continue
		}
		r, err := m.retargetChild(ctx, repoID, parent, child.Number)
		if err != nil {
			log.Warn().Err(err).Int64("number", child.Number).Msg("merge request on the merged branch not retargeted")
		} else if r != nil {
			updated = append(updated, *r)
			log.Info().Int64("number", child.Number).Str("from", parent.Source).Str("to", parent.Target).
				Msg("merge request retargeted after its target was merged")
		}
	}
	return updated
}

func (m *MergeRequests) retargetChild(ctx context.Context, repoID domain.RepoID, parent domain.MergeRequest, number int64) (*mrEdit, error) {
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, repoID, number)
		if err != nil {
			return nil, err
		}
		if !mr.IsOpen() || mr.Target != parent.Source {
			return nil, nil
		}
		cancelled := retarget(&mr, parent.Target)
		mr.UpdatedAt = m.clock.Now().UTC()
		err = m.store.Update(ctx, repoID, mr)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &mrEdit{mr, []string{"target_branch"}, cancelled}, nil
	}
	return nil, domain.ErrConflict
}
