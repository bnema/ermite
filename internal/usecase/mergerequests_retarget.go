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

func (m *MergeRequests) checkNewTarget(ctx context.Context, name domain.RepoName, mr domain.MergeRequest, target string) error {
	var v domain.Violations
	switch {
	case !validTargetBranch(target):
		v.Add("target_branch", "is not a valid branch name")
	case target == mr.Source:
		v.Add("target_branch", "must differ from source_branch")
	default:
		_, err := m.git.BranchHead(ctx, name, target)
		if errors.Is(err, domain.ErrNotFound) {
			v.Add("target_branch", fmt.Sprintf("branch %q does not exist", target))
		} else if err != nil {
			return fmt.Errorf("read branch %q of %q: %w", target, name, err)
		}
	}
	if err := v.Err(); err != nil {
		return err
	}
	open, err := m.store.ListOpen(ctx, name)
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

type retargeted struct {
	mr        domain.MergeRequest
	changed   []string
	cancelled bool
}

func (m *MergeRequests) notifyRetarget(ctx context.Context, p domain.Principal, repo domain.Repo, r retargeted) {
	recordActivity(ctx, m.meta, repo.Name, r.mr.UpdatedAt)
	m.bus.Publish(ctx, domain.MergeRequestEdited{MergeRequest: r.mr, ChangedFields: r.changed, At: r.mr.UpdatedAt, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	if r.cancelled {
		m.bus.Publish(ctx, domain.MergeRequestAutoMergeCancelled{MergeRequest: r.mr, Reason: "retargeted", At: r.mr.UpdatedAt, Visibility: repo.Visibility, CreatedAt: repo.CreatedAt})
	}
	if slices.Contains(r.changed, "target_branch") && m.mergeab != nil {
		m.mergeab.OnOpened(ctx, r.mr)
	}
	if m.links != nil {
		m.links.OnMergeRequestChanged(ctx, p, repo, r.mr.Number)
	}
}

// children classifies open requests targeting the parent's source branch.
func (m *MergeRequests) children(ctx context.Context, name domain.RepoName, parent domain.MergeRequest) (retarget, skip []domain.MergeRequest, err error) {
	open, err := m.store.ListOpen(ctx, name)
	if err != nil {
		return nil, nil, fmt.Errorf("list open merge requests in %q: %w", name, err)
	}
	for _, child := range open {
		if child.Number == parent.Number || child.Target != parent.Source {
			continue
		}
		if child.Source == parent.Target || slices.ContainsFunc(open, func(o domain.MergeRequest) bool {
			return o.Number != child.Number && o.Number != parent.Number && o.Source == child.Source && o.Target == parent.Target
		}) {
			skip = append(skip, child)
		} else {
			retarget = append(retarget, child)
		}
	}
	return retarget, skip, nil
}

// retargetChildren updates the store under the merge lock, deferring notifications.
func (m *MergeRequests) retargetChildren(ctx context.Context, parent domain.MergeRequest) []retargeted {
	ctx = context.WithoutCancel(ctx)
	log := zerowrap.FromCtx(ctx).With().Str("repo", parent.Repo.String()).Int64("parent", parent.Number).Logger()
	children, skipped, err := m.children(ctx, parent.Repo, parent)
	if err != nil {
		log.Warn().Err(err).Msg("merge requests on the merged branch not retargeted")
		return nil
	}
	for _, child := range skipped {
		reason := "duplicate open merge request"
		if child.Source == parent.Target {
			reason = "target would equal source"
		}
		log.Info().Int64("number", child.Number).Str("reason", reason).Msg("merge request kept on a merged branch")
	}
	var updated []retargeted
	for _, child := range children {
		r, err := m.retargetChild(ctx, parent, child.Number)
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

func (m *MergeRequests) retargetChild(ctx context.Context, parent domain.MergeRequest, number int64) (*retargeted, error) {
	for range maxWriteRetries {
		mr, err := m.store.Get(ctx, parent.Repo, number)
		if err != nil {
			return nil, err
		}
		if !mr.IsOpen() || mr.Target != parent.Source {
			return nil, nil
		}
		cancelled := retarget(&mr, parent.Target)
		mr.UpdatedAt = m.clock.Now().UTC()
		err = m.store.Update(ctx, mr)
		if errors.Is(err, domain.ErrConflict) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &retargeted{mr, []string{"target_branch"}, cancelled}, nil
	}
	return nil, domain.ErrConflict
}
