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
		sc, err := c.guardRepo(ctx, &b, t.Repo)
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
		Repo: repo, Ref: ref, Sha: pb.GetSha(), Actor: pb.GetActor(), Trusted: pb.GetTrusted(),
		Pusher: domain.CIPusher{Kind: domain.CIPusherKind(pb.GetPusherKind()), TokenID: pb.GetPusherTokenId()},
	}, nil
}

// DeleteRefTip removes the record of a ref (the ref is deleted).
func (c *CI) DeleteRefTip(ctx context.Context, repo domain.RepoName, ref string) error {
	sc, found, err := lookupScope(ctx, c.db.Snapshot(ctx), repo)
	if !found {
		return err // no repository: no record
	}
	var b kv.Batch
	b.Delete(refTipKey(sc, ref))
	if _, err := c.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("delete ref tip: %w", err)
	}
	return nil
}

// DeleteRefTipIf removes the record of a ref only when it still names sha.
func (c *CI) DeleteRefTipIf(ctx context.Context, repo domain.RepoName, ref, sha string) error {
	for range updateAttemptsTip {
		snap := c.db.Snapshot(ctx)
		sc, found, err := lookupScope(ctx, snap, repo)
		if !found {
			return err // no repository: no record
		}
		key := refTipKey(sc, ref)
		it, ok := snap.Get(ctx, key)
		if !ok {
			return nil
		}
		var pb storagepb.CIRefTip
		if err := proto.Unmarshal(it.Value, &pb); err != nil {
			return fmt.Errorf("decode ref tip: %w", err)
		}
		if pb.GetSha() != sha {
			return nil // a newer push owns the record
		}
		var b kv.Batch
		b.RequireVersion(key, it.Version)
		b.Delete(key)
		_, err = c.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil {
			return fmt.Errorf("delete ref tip: %w", err)
		}
		return nil
	}
	return fmt.Errorf("delete ref tip: %w", domain.ErrConflict)
}
