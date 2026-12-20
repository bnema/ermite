// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/zerowrap"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
)

// The Git directories of the repositories move from repos/<name>.git to
// repos/@<id>.git. The store does not own them, so the move is a handshake
// with the caller of Open:
//
//  1. Open upgrades a store at schemaRekeyed to schemaDirsPending before
//     anything moves. A schema 18 build refuses it (ErrSchemaTooNew), so no
//     build that looks for a directory by name sees a partly moved repos/.
//  2. The caller moves the directories (RepoDirsPending tells it to), each
//     move safe to run again after a crash: Open leaves a store at
//     schemaDirsPending as it is, and the next start moves what is left.
//  3. FinishRepoDirs writes schemaDirsMoved, once every directory moved.
//
// A store created by this build has no directory by name: it starts at
// schemaDirsMoved.
const (
	// schemaDirsPending marks a store whose Git directories may be partly moved.
	schemaDirsPending = 19
	// schemaDirsMoved marks a store whose Git directories are all by ID.
	schemaDirsMoved = 20
)

// RepoDirsPending reports whether the Git directories of the repositories
// may still be named by the repository name: the store is at
// schemaDirsPending. Move them, then call FinishRepoDirs.
func (s *Store) RepoDirsPending(ctx context.Context) (bool, error) {
	v, _, err := s.schema(ctx)
	if err != nil {
		return false, err
	}
	return v == schemaDirsPending, nil
}

// FinishRepoDirs records that every Git directory moved to its ID: the
// store goes from schemaDirsPending to schemaDirsMoved. A store already at
// schemaDirsMoved is left as it is.
func (s *Store) FinishRepoDirs(ctx context.Context) error {
	v, version, err := s.schema(ctx)
	if err != nil {
		return err
	}
	switch v {
	case schemaDirsMoved:
		return nil
	case schemaDirsPending:
	default:
		return fmt.Errorf("finish repository directories: storage schema is %d, not %d", v, schemaDirsPending)
	}
	var b kv.Batch
	b.RequireVersion([]byte(schemaKey), version)
	b.Put([]byte(schemaKey), mustMarshal(&storagepb.SchemaVersion{Version: schemaDirsMoved}))
	if _, err := s.db.Apply(ctx, &b); err != nil {
		return fmt.Errorf("finish repository directories: %w", err)
	}
	log := zerowrap.FromCtx(ctx)
	log.Info().Uint32("from", v).Uint32("schema", schemaDirsMoved).Msg("storage schema upgraded")
	return nil
}

// schema reads the schema key: its version and the version of its item.
func (s *Store) schema(ctx context.Context) (uint32, uint64, error) {
	item, ok := s.db.Get(ctx, []byte(schemaKey))
	if !ok {
		return 0, 0, errors.New("read storage schema: missing")
	}
	var sv storagepb.SchemaVersion
	if err := proto.Unmarshal(item.Value, &sv); err != nil {
		return 0, 0, fmt.Errorf("decode storage schema: %w", err)
	}
	return sv.GetVersion(), item.Version, nil
}
