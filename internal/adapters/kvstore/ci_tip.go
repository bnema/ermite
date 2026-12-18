// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Who moves a branch or a tag to its object (CI-3, D1; domain.CIRefTip):
//
//	cireftip/<scope>/<full ref name>     CIRefTip
//
// Written under the guard of the repository key, deleted with the repository
// (repoDataFamilies). Ref names hold '/', so the key is split at the first '/' after the
// scope of the repository (repoScope), which holds none.
const refTipPrefix = "cireftip/"

var _ ports.CIRefTipStore = (*CI)(nil)

func refTipKey(sc repoScope, ref string) []byte {
	return []byte(sc.prefix(refTipPrefix) + ref)
}

// updateAttemptsTip bounds the retries of a write that conflicts with another
// write of the repository.
const updateAttemptsTip = 8

// WriteRefTips records who moves the refs of tips and removes the records of
// the refs of deleted, all in one batch pinned to the repository id: either
// every record changes or none does. A conflict retries the whole batch. A
// repository that does not exist, or that no longer has the ID id, is
// domain.ErrNotFound; a tip of another repository, or a ref named twice, is
// domain.ErrInvalid; a batch over the limit of the database is
// ports.ErrRefTipsTooLarge.
func (c *CI) WriteRefTips(ctx context.Context, repo domain.RepoName, id domain.RepoID, tips []domain.CIRefTip, deleted []string) error {
	return c.writeRefTipsWithApply(ctx, repo, id, tips, deleted, c.db.Apply)
}

func (c *CI) writeRefTipsWithApply(ctx context.Context, repo domain.RepoName, id domain.RepoID, tips []domain.CIRefTip, deleted []string, apply func(context.Context, *kv.Batch) (uint64, error)) error {
	if len(tips) == 0 && len(deleted) == 0 {
		return nil
	}
	vals := make([][]byte, len(tips))
	seen := make(map[string]bool, len(tips)+len(deleted))
	for _, ref := range deleted {
		if seen[ref] {
			return fmt.Errorf("delete ref tip %s: named twice: %w", ref, domain.ErrInvalid)
		}
		seen[ref] = true
	}
	for i, t := range tips {
		if t.Repo != repo || t.RepoID != id {
			return fmt.Errorf("store ref tip %s: not of repository %q: %w", t.Ref, repo, domain.ErrInvalid)
		}
		if seen[t.Ref] {
			return fmt.Errorf("store ref tip %s: named twice: %w", t.Ref, domain.ErrInvalid)
		}
		seen[t.Ref] = true
		val, err := proto.Marshal(&storagepb.CIRefTip{
			Sha: t.Sha, Actor: t.Actor, Trusted: t.Trusted,
			PusherKind: string(t.Pusher.Kind), PusherTokenId: t.Pusher.TokenID,
		})
		if err != nil {
			return fmt.Errorf("encode ref tip: %w", err)
		}
		vals[i] = val
	}
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, repo, id)
		if err != nil {
			return err
		}
		for i, t := range tips {
			b.Put(refTipKey(sc, t.Ref), vals[i])
		}
		for _, ref := range deleted {
			b.Delete(refTipKey(sc, ref))
		}
		_, err = apply(ctx, &b)
		switch {
		case errors.Is(err, kv.ErrConflict):
			continue
		case errors.Is(err, kv.ErrBatchTooLarge):
			return fmt.Errorf("store %d ref tips and delete %d: %w", len(tips), len(deleted), ports.ErrRefTipsTooLarge)
		case err != nil:
			return fmt.Errorf("store ref tips: %w", err)
		}
		return nil
	}
	return fmt.Errorf("store ref tips: %w", domain.ErrConflict)
}

// GetRefTip reads the record of a ref of the repository of ID id, or
// domain.ErrNotFound.
func (c *CI) GetRefTip(ctx context.Context, id domain.RepoID, ref string) (domain.CIRefTip, error) {
	snap := c.db.Snapshot(ctx)
	sc, repo, err := liveScopeOf(ctx, snap, id)
	if err != nil {
		return domain.CIRefTip{}, err
	}
	it, ok := snap.Get(ctx, refTipKey(sc, ref))
	if !ok {
		return domain.CIRefTip{}, domain.ErrNotFound
	}
	var pb storagepb.CIRefTip
	if err := proto.Unmarshal(it.Value, &pb); err != nil {
		return domain.CIRefTip{}, fmt.Errorf("decode ref tip: %w", err)
	}
	return domain.CIRefTip{
		Repo: repo, RepoID: sc.id(), Ref: ref, Sha: pb.GetSha(), Actor: pb.GetActor(), Trusted: pb.GetTrusted(),
		Pusher: domain.CIPusher{Kind: domain.CIPusherKind(pb.GetPusherKind()), TokenID: pb.GetPusherTokenId()},
	}, nil
}

// DeleteRefTipIf removes the record of a ref only when it still names sha.
func (c *CI) DeleteRefTipIf(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref, sha string) error {
	return c.deleteRefTipWithApply(ctx, repo, id, ref, sha, c.db.Apply)
}

func (c *CI) deleteRefTipWithApply(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref, sha string, apply func(context.Context, *kv.Batch) (uint64, error)) error {
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, repo, id)
		if err != nil {
			return err
		}
		key := refTipKey(sc, ref)
		it, ok := c.db.Get(ctx, key)
		if !ok {
			return nil
		}
		var pb storagepb.CIRefTip
		if err := proto.Unmarshal(it.Value, &pb); err != nil {
			return fmt.Errorf("decode ref tip: %w", err)
		}
		if pb.GetSha() != sha {
			return nil
		}
		b.RequireVersion(key, it.Version)
		b.Delete(key)
		if _, err := apply(ctx, &b); errors.Is(err, kv.ErrConflict) {
			continue
		} else if err != nil {
			return fmt.Errorf("delete ref tip: %w", err)
		}
		return nil
	}
	return fmt.Errorf("delete ref tip: %w", domain.ErrConflict)
}
