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

// PutRefTip records who moves the ref to its object. A repository that does not
// exist is domain.ErrNotFound.
func (c *CI) PutRefTip(ctx context.Context, t domain.CIRefTip) error {
	val, err := proto.Marshal(&storagepb.CIRefTip{
		Sha: t.Sha, Actor: t.Actor, Trusted: t.Trusted,
		PusherKind: string(t.Pusher.Kind), PusherTokenId: t.Pusher.TokenID,
	})
	if err != nil {
		return fmt.Errorf("encode ref tip: %w", err)
	}
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, t.Repo, t.RepoID)
		if err != nil {
			return err
		}
		b.Put(refTipKey(sc, t.Ref), val)
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("store ref tip: %w", err)
		}
		return nil
	}
	return fmt.Errorf("store ref tip: %w", domain.ErrConflict)
}

// GetRefTip reads the record of a ref, or domain.ErrNotFound.
func (c *CI) GetRefTip(ctx context.Context, repo domain.RepoName, ref string) (domain.CIRefTip, error) {
	snap := c.db.Snapshot(ctx)
	sc, _, err := repoScopeOf(ctx, snap, repo)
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

// DeleteRefTip removes the record of a ref (the ref is deleted).
func (c *CI) DeleteRefTip(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref string) error {
	return c.deleteRefTip(ctx, repo, id, ref, nil)
}

// DeleteRefTipIf removes the record of a ref only when it still names sha.
func (c *CI) DeleteRefTipIf(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref, sha string) error {
	return c.deleteRefTip(ctx, repo, id, ref, &sha)
}

func (c *CI) deleteRefTip(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref string, sha *string) error {
	return c.deleteRefTipWithApply(ctx, repo, id, ref, sha, c.db.Apply)
}

func (c *CI) deleteRefTipWithApply(ctx context.Context, repo domain.RepoName, id domain.RepoID, ref string, sha *string, apply func(context.Context, *kv.Batch) (uint64, error)) error {
	for range updateAttemptsTip {
		var b kv.Batch
		sc, err := c.guardAuthorizedRepo(ctx, &b, repo, id)
		if err != nil {
			return err
		}
		key := refTipKey(sc, ref)
		if sha != nil {
			it, ok := c.db.Get(ctx, key)
			if !ok {
				return nil
			}
			var pb storagepb.CIRefTip
			if err := proto.Unmarshal(it.Value, &pb); err != nil {
				return fmt.Errorf("decode ref tip: %w", err)
			}
			if pb.GetSha() != *sha {
				return nil
			}
			b.RequireVersion(key, it.Version)
		}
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
