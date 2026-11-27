// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"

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
