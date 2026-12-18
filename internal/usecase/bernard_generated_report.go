// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"fmt"
	"strings"

	"bnema.dev/ermite/internal/domain"
)

// The report carries only content. Check types against the job's base tree;
// WriteTree preserves existing modes and creates regular 0644 files. The runner
// must reject symlinks, deletions and mode changes before reporting.
func (b *Bernard) readGeneratedInputs(ctx context.Context, repo domain.RepoName, rev domain.Revision, after map[domain.TreePath][]byte, generate *domain.DependencyGenerate, before map[domain.TreePath][]byte) error {
	trees := map[domain.TreePath]domain.Tree{}
	for p := range after {
		present, err := b.reportTargetExists(ctx, repo, rev, p, trees)
		if err != nil {
			return err
		}
		if !present || !generate.Allows(p) {
			continue
		}
		data, ok, err := b.readDepsFile(ctx, repo, rev, p, maxReportFileBytes)
		if err != nil {
			return err
		}
		if !ok {
			// The old file is larger than any report entry, so it cannot be unchanged.
			continue
		}
		before[p] = data
	}
	return nil
}

func (b *Bernard) reportTargetExists(ctx context.Context, repo domain.RepoName, rev domain.Revision, p domain.TreePath, trees map[domain.TreePath]domain.Tree) (bool, error) {
	parts := strings.Split(p.String(), "/")
	for i, part := range parts {
		dir, err := domain.ParseTreePath(strings.Join(parts[:i], "/"))
		if err != nil {
			return false, err
		}
		tree, ok := trees[dir]
		if !ok {
			tree, err = b.cfg.Reader.GetTree(ctx, repo, rev, dir, false)
			if err != nil {
				return false, err
			}
			trees[dir] = tree
		}
		kind, err := reportEntryKind(tree, part, p)
		if err != nil || kind == "" {
			return false, err
		}
		if i == len(parts)-1 {
			if kind == domain.EntryFile || kind == domain.EntryExecutable {
				return true, nil
			}
			break
		}
		if kind != domain.EntryDirectory {
			break
		}
	}
	return false, fmt.Errorf("%w: %q is not a regular file or has a non-directory parent", domain.ErrInvalid, p)
}

func reportEntryKind(tree domain.Tree, name string, p domain.TreePath) (domain.EntryKind, error) {
	for _, entry := range tree.Entries {
		if entry.Name == name {
			if entry.Kind == "" {
				return "", fmt.Errorf("%w: unknown entry type for %q", domain.ErrInvalid, p)
			}
			return entry.Kind, nil
		}
	}
	if tree.Truncated {
		return "", fmt.Errorf("%w: cannot verify %q in a truncated base directory", domain.ErrPreconditionFailed, p)
	}
	return "", nil
}
