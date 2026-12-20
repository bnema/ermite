// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// The workflows a repository disabled (`ermite workflow disable`):
//
//	ciwfoff/<scope>/<workflow path>     CIWorkflowDisabled
//
// <workflow path> is ".github/workflows/<file>", whether or not the file exists.
// Written under the guard of the repository key, deleted with the repository
// (repoDataFamilies).
const workflowOffPrefix = "ciwfoff/"

var _ ports.CIWorkflowStore = (*CI)(nil)

func workflowOffKey(sc repoScope, path string) []byte {
	return []byte(workflowOffPrefixOf(sc) + path)
}

func workflowOffPrefixOf(sc repoScope) string { return sc.prefix(workflowOffPrefix) }

// DisableWorkflow records the path as disabled. One already disabled keeps its
// date. A repository that does not exist is domain.ErrNotFound.
func (c *CI) DisableWorkflow(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, path string, at time.Time) error {
	val, err := proto.Marshal(&storagepb.CIWorkflowDisabled{DisabledAt: timestamppb.New(at)})
	if err != nil {
		return fmt.Errorf("encode disabled workflow: %w", err)
	}
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, repo, repoID)
		if err != nil {
			return err
		}
		key := workflowOffKey(sc, path)
		if _, ok := c.db.Get(ctx, key); ok {
			return nil
		}
		b.RequireAbsent(key)
		b.Put(key, val)
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("store disabled workflow: %w", err)
		}
		return nil
	}
	return fmt.Errorf("store disabled workflow: %w", domain.ErrConflict)
}

// EnableWorkflow removes the record of the path.
func (c *CI) EnableWorkflow(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, path string) error {
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, repo, repoID)
		if err != nil {
			return err
		}
		b.Delete(workflowOffKey(sc, path))
		if _, err := c.db.Apply(ctx, &b); errors.Is(err, kv.ErrConflict) {
			continue
		} else if err != nil {
			return fmt.Errorf("delete disabled workflow: %w", err)
		}
		return nil
	}
	return fmt.Errorf("delete disabled workflow: %w", domain.ErrConflict)
}

// DisabledWorkflows returns the disabled paths of the repository of ID id,
// sorted.
func (c *CI) DisabledWorkflows(ctx context.Context, id domain.RepoID) ([]string, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, err := liveScopeOf(ctx, snap, id)
	if err != nil {
		return nil, err
	}
	prefix := workflowOffPrefixOf(sc)
	var out []string
	for k := range snap.Prefix(ctx, []byte(prefix)) {
		out = append(out, strings.TrimPrefix(string(k), prefix))
	}
	sort.Strings(out)
	return out, nil
}
