// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

const (
	attachmentPrefix      = "attach/"
	attachmentIDPrefix    = "attachid/"
	attachmentUsagePrefix = "attachuse/"
)

// Attachments stores image metadata and quota, not the image bytes.
type Attachments struct{ db *kv.DB }

var _ ports.AttachmentStore = (*Attachments)(nil)

func (s *Store) Attachments() *Attachments { return &Attachments{db: s.db} }

// Repository identity and attachment ID are carried by the key, never the value.
type attachmentRecord struct {
	Name        string    `json:"name"`
	Size        int64     `json:"size"`
	Uploader    string    `json:"uploader"`
	CreatedAt   time.Time `json:"created_at"`
	ContentType string    `json:"content_type,omitempty"`
	Digest      string    `json:"digest,omitempty"` // empty until published
}

func attachmentKey(sc repoScope, id string) []byte { return []byte(sc.prefix(attachmentPrefix) + id) }
func attachmentIDKey(id string) []byte             { return []byte(attachmentIDPrefix + id) }

func attachmentDependents(ctx context.Context, snap *kv.Snapshot, key []byte, _ kv.Item) [][]byte {
	sc, id, ok := cutScope(key, attachmentPrefix)
	if !ok {
		return nil
	}
	index := attachmentIDKey(id)
	if item, ok := snap.Get(ctx, index); ok && string(item.Value) == string(sc) {
		return [][]byte{index}
	}
	return nil
}

func (s *Attachments) ReserveAttachment(ctx context.Context, a domain.Attachment, quota int64) error {
	if !validRepoID(domain.RepoID(a.ID)) {
		return domain.ErrInvalid
	}
	if err := domain.ValidateAttachmentSize(a.Size, quota); err != nil {
		return err
	}
	rec := attachmentRecord{Name: a.Name, Size: a.Size, Uploader: a.Uploader, CreatedAt: a.CreatedAt}
	value, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return s.write(ctx, a.RepoID, func(snap *kv.Snapshot, sc repoScope, b *kv.Batch) error {
		if _, ok := snap.Get(ctx, attachmentIDKey(a.ID)); ok {
			return domain.ErrAlreadyExists
		}
		if err := changeAttachmentUsage(ctx, snap, b, sc, a.Size, quota); err != nil {
			return err
		}
		b.RequireAbsent(attachmentIDKey(a.ID))
		b.RequireAbsent(attachmentKey(sc, a.ID))
		b.Put(attachmentIDKey(a.ID), []byte(sc))
		b.Put(attachmentKey(sc, a.ID), value)
		return nil
	})
}

func (s *Attachments) PublishAttachment(ctx context.Context, a domain.Attachment) error {
	if a.Digest == "" || a.ContentType == "" {
		return domain.ErrInvalid
	}
	return s.write(ctx, a.RepoID, func(snap *kv.Snapshot, sc repoScope, b *kv.Batch) error {
		key := attachmentKey(sc, a.ID)
		rec, item, err := readAttachmentRecord(ctx, snap, key)
		if err != nil {
			return err
		}
		if rec.Digest != "" {
			return domain.ErrConflict
		}
		rec.ContentType, rec.Digest = a.ContentType, a.Digest
		value, err := json.Marshal(rec)
		if err != nil {
			return err
		}
		b.RequireVersion(key, item.Version)
		b.Put(key, value)
		return nil
	})
}

func (s *Attachments) RefundAttachment(ctx context.Context, repoID domain.RepoID, id string) error {
	return s.write(ctx, repoID, func(snap *kv.Snapshot, sc repoScope, b *kv.Batch) error {
		key := attachmentKey(sc, id)
		rec, item, err := readAttachmentRecord(ctx, snap, key)
		if err != nil {
			return err
		}
		if rec.Digest != "" {
			return domain.ErrConflict
		}
		if err := changeAttachmentUsage(ctx, snap, b, sc, -rec.Size, 0); err != nil {
			return err
		}
		b.RequireVersion(key, item.Version)
		b.Delete(attachmentIDKey(id))
		b.Delete(key)
		return nil
	})
}

func (s *Attachments) GetAttachment(ctx context.Context, id string) (domain.Attachment, error) {
	snap := s.db.Snapshot(ctx)
	index, ok := snap.Get(ctx, attachmentIDKey(id))
	if !ok {
		return domain.Attachment{}, domain.ErrNotFound
	}
	sc, ok := parseScope(string(index.Value))
	if !ok {
		return domain.Attachment{}, fmt.Errorf("%w: malformed attachment index", domain.ErrInvalid)
	}
	if repoFenced(ctx, snap, sc) {
		return domain.Attachment{}, domain.ErrNotFound
	}
	rec, _, err := readAttachmentRecord(ctx, snap, attachmentKey(sc, id))
	if err != nil {
		return domain.Attachment{}, err
	}
	if rec.Digest == "" {
		return domain.Attachment{}, domain.ErrNotFound
	}
	name, err := nameOfScope(ctx, snap, sc)
	if err != nil {
		return domain.Attachment{}, err
	}
	return domain.Attachment{ID: id, RepoID: sc.id(), Repo: name, Name: rec.Name, Size: rec.Size, Uploader: rec.Uploader, CreatedAt: rec.CreatedAt, ContentType: rec.ContentType, Digest: rec.Digest}, nil
}

func readAttachmentRecord(ctx context.Context, snap *kv.Snapshot, key []byte) (attachmentRecord, kv.Item, error) {
	var rec attachmentRecord
	item, ok := snap.Get(ctx, key)
	if !ok {
		return rec, item, domain.ErrNotFound
	}
	if err := json.Unmarshal(item.Value, &rec); err != nil {
		return rec, item, fmt.Errorf("decode attachment: %w", err)
	}
	if rec.Size <= 0 {
		return rec, item, fmt.Errorf("%w: nonpositive stored attachment size", domain.ErrInvalid)
	}
	return rec, item, nil
}

func changeAttachmentUsage(ctx context.Context, snap *kv.Snapshot, b *kv.Batch, sc repoScope, delta, quota int64) error {
	key := sc.key(attachmentUsagePrefix)
	var used int64
	if item, ok := snap.Get(ctx, key); ok {
		n, err := strconv.ParseInt(string(item.Value), 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("%w: malformed attachment usage", domain.ErrInvalid)
		}
		used = n
		b.RequireVersion(key, item.Version)
	} else {
		b.RequireAbsent(key)
	}
	if delta > 0 {
		if err := domain.CheckAttachmentQuota(used, delta, quota); err != nil {
			return err
		}
	}
	if delta < -used {
		return fmt.Errorf("%w: attachment usage underflow", domain.ErrInvalid)
	}
	b.Put(key, strconv.AppendInt(nil, used+delta, 10))
	return nil
}

func (s *Attachments) write(ctx context.Context, id domain.RepoID, stage func(*kv.Snapshot, repoScope, *kv.Batch) error) error {
	sc := scopeOf(id)
	for range deleteTries {
		if err := ctx.Err(); err != nil {
			return err
		}
		snap := s.db.Snapshot(ctx)
		name, err := nameOfScope(ctx, snap, sc)
		if err != nil {
			return err
		}
		got, item, err := repoScopeOf(ctx, snap, name)
		if err != nil {
			return err
		}
		if got != sc || repoFenced(ctx, snap, sc) {
			return domain.ErrNotFound
		}
		var b kv.Batch
		guardRepoItem(&b, name, sc, item)
		if err := stage(snap, sc, &b); err != nil {
			return err
		}
		if _, err := s.db.Apply(ctx, &b); !errors.Is(err, kv.ErrConflict) {
			return err
		}
	}
	return domain.ErrConflict
}
