// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Deps is the ermite-kv backed ports.DepsStore. It shares the database of the
// Store it comes from (Store already has Get, List and Mutate for repositories).
type Deps struct {
	db *kv.DB
}

var _ ports.DepsStore = (*Deps)(nil)

// Deps returns the Bernard store over the same database. It is valid until the
// Store is closed.
func (s *Store) Deps() *Deps { return &Deps{db: s.db} }

// Key layout of the Bernard records:
//
//	dpend/<scope>                                         whole RepoDeps record
//	dign/<scope>/<eco>/<dir>/<name>@<version>             ignore marker (empty value)
//	dseen/<eco>/<name>@<version>@<sha>                    first-seen time, global
//
// <scope> is that of the repository (repoScope: its ID), so a rename leaves
// the records where they are; it holds no "/". Every write under it guards the
// repository record it was read from (guardRepoScope). Every free-form
// component (eco, dir, name, version, sha) goes through escapeDepsPart, so a
// "/" or "@" inside a module path, directory or version cannot move a boundary
// and make two refs share a key.
const (
	depsPendPrefix = "dpend/"
	depsIgnPrefix  = "dign/"
	depsSeenPrefix = "dseen/"
)

func depsPendKey(sc repoScope) []byte { return sc.key(depsPendPrefix) }

func depsIgnoreRepoPrefix(sc repoScope) string { return sc.prefix(depsIgnPrefix) }

func depsIgnoreKey(sc repoScope, ref domain.DepRef) []byte {
	return []byte(depsIgnoreRepoPrefix(sc) +
		escapeDepsPart(string(ref.Ecosystem)) + "/" +
		escapeDepsPart(ref.Directory) + "/" +
		escapeDepsPart(ref.Name) + "@" + escapeDepsPart(ref.Version))
}

func depsSeenKey(eco domain.DepsEcosystem, name, version, sha string) []byte {
	return []byte(depsSeenPrefix + escapeDepsPart(string(eco)) + "/" +
		escapeDepsPart(name) + "@" + escapeDepsPart(version) + "@" + escapeDepsPart(sha))
}

// escapeDepsPart percent-encodes every byte but [A-Za-z0-9._~-], so the output
// holds neither "/" nor "@" nor "%" except as an escape. The empty string (the
// repository root directory, an action without sha) is written as a lone "%",
// which no escaped non-empty string can equal.
func escapeDepsPart(s string) string {
	if s == "" {
		return "%"
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '_', c == '~', c == '-':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

// Get returns the record of repo, with an empty base batch when absent or when
// no repository has the name.
func (d *Deps) Get(ctx context.Context, repo domain.RepoName) (domain.RepoDeps, error) {
	snap := d.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	item, ok := snap.Get(ctx, depsPendKey(sc))
	if !found || !ok {
		return domain.RepoDeps{Repo: repo, RepoID: sc.id(), Batches: []domain.DepBatch{{}}}, nil
	}
	return decodeRepoDeps(item.Value, repo, sc.id())
}

// List returns every record ordered by repository. The scope of a record is
// named through the repo/ records of the same snapshot: a record of a scope no
// repository has is skipped, and a repo/ record that does not decode is
// logged and the record of its repository skipped.
func (d *Deps) List(ctx context.Context) ([]domain.RepoDeps, error) {
	snap := d.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, depsPendPrefix)
	if err != nil {
		return nil, err
	}
	warnBadRepoRecords(ctx, "dependency records", bad)
	var out []domain.RepoDeps
	for key, item := range snap.Prefix(ctx, []byte(depsPendPrefix)) {
		sc := repoScope(strings.TrimPrefix(string(key), depsPendPrefix))
		repo, ok := names[sc]
		if !ok {
			continue
		}
		rd, err := decodeRepoDeps(item.Value, repo, sc.id())
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", key, err)
		}
		out = append(out, rd)
	}
	slices.SortFunc(out, func(a, b domain.RepoDeps) int { return strings.Compare(a.Repo.String(), b.Repo.String()) })
	return out, nil
}

// MutateForRepo applies fn under the version it read (or the absence of the
// record, which it creates). changed=false writes nothing. The record is keyed
// by the scope of id, and every attempt guards the repository record and
// checks that it still has that ID: a change to a repository that does not
// exist, was deleted meanwhile, or that the name no longer names (deleted and
// created again) is domain.ErrNotFound, on the first attempt as on a retry.
func (d *Deps) MutateForRepo(ctx context.Context, repo domain.RepoName, id domain.RepoID, fn func(*domain.RepoDeps) (bool, error)) (domain.RepoDeps, error) {
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return domain.RepoDeps{}, err
		}
		rd, done, err := d.mutateOnce(ctx, repo, id, fn)
		if errors.Is(err, kv.ErrConflict) {
			continue
		}
		if err != nil || done {
			return rd, err
		}
	}
	return domain.RepoDeps{}, fmt.Errorf("mutate deps of %q: %w", repo, domain.ErrConflict)
}

// mutateOnce is one attempt of MutateForRepo. A kv.ErrConflict from the batch
// is returned as is for the caller to retry; done reports a result without a
// write.
func (d *Deps) mutateOnce(ctx context.Context, repo domain.RepoName, id domain.RepoID, fn func(*domain.RepoDeps) (bool, error)) (domain.RepoDeps, bool, error) {
	snap := d.db.Snapshot(ctx)
	sc, repoItem, err := repoScopeOf(ctx, snap, repo)
	if err != nil {
		return domain.RepoDeps{}, true, err
	}
	if id == "" || sc.id() != id || repoFenced(ctx, snap, sc) { // replaced, or being deleted
		return domain.RepoDeps{}, true, domain.ErrNotFound
	}
	key := depsPendKey(sc)
	item, ok := snap.Get(ctx, key)
	rd, changed, err := mutateDepsRecord(repo, id, item, ok, fn)
	if err != nil {
		return domain.RepoDeps{}, true, err
	}
	if !changed {
		if ok {
			rd, err = decodeRepoDeps(item.Value, repo, id)
			return rd, true, err
		}
		return domain.RepoDeps{Repo: repo, RepoID: id, Batches: []domain.DepBatch{{}}}, true, nil
	}
	val, err := encodeRepoDeps(rd)
	if err != nil {
		return domain.RepoDeps{}, true, err
	}
	var b kv.Batch
	guardRepoItem(&b, repo, sc, repoItem)
	if ok {
		b.RequireVersion(key, item.Version)
	} else {
		b.RequireAbsent(key)
	}
	b.Put(key, val)
	if _, err := d.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return domain.RepoDeps{}, false, err
		}
		return domain.RepoDeps{}, true, fmt.Errorf("mutate deps of %q: %w", repo, err)
	}
	rd, err = decodeRepoDeps(val, repo, id)
	return rd, true, err
}

func mutateDepsRecord(repo domain.RepoName, id domain.RepoID, item kv.Item, ok bool, fn func(*domain.RepoDeps) (bool, error)) (domain.RepoDeps, bool, error) {
	rd := domain.RepoDeps{Repo: repo, RepoID: id, Batches: []domain.DepBatch{{}}}
	if ok {
		var err error
		if rd, err = decodeRepoDeps(item.Value, repo, id); err != nil {
			return domain.RepoDeps{}, false, err
		}
	}
	changed, err := fn(&rd)
	if err != nil {
		return domain.RepoDeps{}, false, err
	}
	if rd.Repo != repo {
		return domain.RepoDeps{}, false, fmt.Errorf("mutate deps repository name: %w", domain.ErrInvalidName)
	}
	return rd, changed, nil
}

// IgnoreForRepo records refs as ignored for the repository of ID id; writing
// an existing marker again changes nothing. Every attempt guards the
// repository record and its ID (writePinnedRepoID): domain.ErrNotFound when
// the repository does not exist or the name names another one.
func (d *Deps) IgnoreForRepo(ctx context.Context, repo domain.RepoName, id domain.RepoID, refs []domain.DepRef) error {
	if len(refs) == 0 {
		return nil
	}
	return writePinnedRepoID(ctx, d.db, repo, id, repoMutationTries, "ignore dependencies", stageIgnores(refs))
}

// stageIgnores is the stage of IgnoreForRepo: the markers of refs under the
// scope of the guarded repository.
func stageIgnores(refs []domain.DepRef) func(b *kv.Batch, sc repoScope) error {
	return func(b *kv.Batch, sc repoScope) error {
		for _, ref := range refs {
			b.Put(depsIgnoreKey(sc, ref), nil)
		}
		return nil
	}
}

// IsIgnored reports whether ref is ignored for repo; nothing is ignored for a
// repository that does not exist.
func (d *Deps) IsIgnored(ctx context.Context, repo domain.RepoName, ref domain.DepRef) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	snap := d.db.Snapshot(ctx)
	sc, found, err := lookupScope(ctx, snap, repo)
	if err != nil || !found {
		return false, err
	}
	_, ok := snap.Get(ctx, depsIgnoreKey(sc, ref))
	return ok, nil
}

// FirstSeen returns the recorded first-seen time, recording at if none exists.
func (d *Deps) FirstSeen(ctx context.Context, eco domain.DepsEcosystem, name, version, sha string, at time.Time) (time.Time, error) {
	key := depsSeenKey(eco, name, version, sha)
	val := mustMarshal(&storagepb.DepFirstSeen{At: encodeTime(at)})
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return time.Time{}, err
		}
		if item, ok := d.db.Get(ctx, key); ok {
			return decodeFirstSeen(item.Value)
		}
		var b kv.Batch
		b.RequireAbsent(key)
		b.Put(key, val)
		_, err := d.db.Apply(ctx, &b)
		if errors.Is(err, kv.ErrConflict) {
			continue // lost the race: re-read the winner's time
		}
		if err != nil {
			return time.Time{}, fmt.Errorf("record first seen of %s: %w", name, err)
		}
		return decodeFirstSeen(val)
	}
	return time.Time{}, domain.ErrConflict
}

func decodeFirstSeen(val []byte) (time.Time, error) {
	var pb storagepb.DepFirstSeen
	if err := proto.Unmarshal(val, &pb); err != nil {
		return time.Time{}, fmt.Errorf("decode first seen: %w", err)
	}
	return decodeTime(pb.GetAt()), nil
}

func encodeDepRef(r domain.DepRef) *storagepb.DepRef {
	return &storagepb.DepRef{Ecosystem: string(r.Ecosystem), Directory: r.Directory, Name: r.Name, Version: r.Version}
}

func decodeDepRef(pb *storagepb.DepRef) domain.DepRef {
	return domain.DepRef{Ecosystem: domain.DepsEcosystem(pb.GetEcosystem()), Directory: pb.GetDirectory(), Name: pb.GetName(), Version: pb.GetVersion()}
}

func encodeDepUpdate(u domain.DepUpdate) *storagepb.DepUpdate {
	return &storagepb.DepUpdate{Ref: encodeDepRef(u.DepRef), Current: u.Current, Kind: int32(u.Kind), New: u.New, NewName: u.NewName}
}

func decodeDepUpdate(u *storagepb.DepUpdate) domain.DepUpdate {
	return domain.DepUpdate{DepRef: decodeDepRef(u.GetRef()), Current: u.GetCurrent(), Kind: domain.DepKind(u.GetKind()), New: u.GetNew(), NewName: u.GetNewName()}
}

func encodeRepoDeps(rd domain.RepoDeps) ([]byte, error) {
	if rd.Repo.IsZero() {
		return nil, fmt.Errorf("%w: empty name", domain.ErrInvalidName)
	}
	pb := &storagepb.RepoDeps{
		Repo:             rd.Repo.String(),
		CheckedAt:        encodeTime(rd.CheckedAt),
		SnoozedUntil:     encodeTime(rd.SnoozedUntil),
		AutoOpenDisabled: rd.AutoOpenDisabled,
		AutoOpenWindowAt: encodeTime(rd.AutoOpenWindowAt),
	}
	if g := rd.Generate; g != nil {
		pb.Generate = &storagepb.DependencyGenerate{Command: g.Command, Paths: g.Paths}
	}
	for _, n := range rd.SplitOut {
		pb.SplitOut = append(pb.SplitOut, &storagepb.DepName{Ecosystem: string(n.Ecosystem), Name: n.Name})
	}
	rd.Base()
	batches := rd.Batches
	for _, batch := range batches {
		pb.Batches = append(pb.Batches, encodeDepBatch(batch))
	}
	val, err := proto.MarshalOptions{Deterministic: true}.Marshal(pb)
	if err != nil {
		return nil, fmt.Errorf("%w: deps record is not valid UTF-8", domain.ErrInvalid)
	}
	return val, nil
}

func decodeRepoDeps(val []byte, repo domain.RepoName, id domain.RepoID) (domain.RepoDeps, error) {
	var pb storagepb.RepoDeps
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.RepoDeps{}, fmt.Errorf("decode deps record: %w", err)
	}
	rd := domain.RepoDeps{
		RepoID:           id,
		Repo:             repo,
		CheckedAt:        decodeTime(pb.GetCheckedAt()),
		SnoozedUntil:     decodeTime(pb.GetSnoozedUntil()),
		AutoOpenDisabled: pb.GetAutoOpenDisabled(),
		AutoOpenWindowAt: decodeTime(pb.GetAutoOpenWindowAt()),
	}
	if g := pb.GetGenerate(); g != nil {
		rd.Generate = &domain.DependencyGenerate{Command: g.GetCommand(), Paths: g.GetPaths()}
	}
	for _, n := range pb.GetSplitOut() {
		rd.SplitOut = append(rd.SplitOut, domain.DepName{Ecosystem: domain.DepsEcosystem(n.GetEcosystem()), Name: n.GetName()})
	}
	for _, batch := range pb.GetBatches() {
		b, err := decodeDepBatch(batch)
		if err != nil {
			return domain.RepoDeps{}, err
		}
		rd.Batches = append(rd.Batches, b)
	}
	rd.Base()
	return rd, nil
}

func encodeDepBatch(b domain.DepBatch) *storagepb.DepBatch {
	pb := &storagepb.DepBatch{Key: string(b.Key), State: int32(b.State), Error: b.Error, RunId: b.RunID, Mr: b.MR,
		Branch: b.Branch, Adopted: b.Adopted, QueuedAt: encodeTime(b.QueuedAt), Manual: b.Manual, Repro: b.Repro,
	}
	if !b.Head.IsZero() {
		pb.Head = b.Head.String()
	}
	if !b.Pending.IsZero() {
		pb.Pending = b.Pending.String()
	}
	if !b.PendingPrev.IsZero() {
		pb.PendingPrev = b.PendingPrev.String()
	}
	for _, d := range b.Drafts {
		pb.Drafts = append(pb.Drafts, &storagepb.DepDraft{Sha: d.Sha.String(), Created: d.Created})
	}
	for _, u := range b.Updates {
		pb.Updates = append(pb.Updates, encodeDepUpdate(u))
	}
	for _, u := range b.RunUpdates {
		pb.RunUpdates = append(pb.RunUpdates, encodeDepUpdate(u))
	}
	for _, r := range b.MRVersions {
		pb.MrVersions = append(pb.MrVersions, encodeDepRef(r))
	}
	for _, u := range b.MRUpdates {
		pb.MrUpdates = append(pb.MrUpdates, encodeDepUpdate(u))
	}
	return pb
}

func decodeDepBatch(pb *storagepb.DepBatch) (domain.DepBatch, error) {
	b := domain.DepBatch{Key: domain.DepBatchKey(pb.GetKey()), State: domain.DepsState(pb.GetState()), Error: pb.GetError(), RunID: pb.GetRunId(), MR: pb.GetMr(),
		Branch: pb.GetBranch(), Adopted: pb.GetAdopted(), QueuedAt: decodeTime(pb.GetQueuedAt()), Manual: pb.GetManual(), Repro: pb.GetRepro(),
	}
	if pb.GetHead() != "" {
		var err error
		if b.Head, err = domain.ParseObjectID(pb.GetHead()); err != nil {
			return domain.DepBatch{}, fmt.Errorf("decode deps batch head: %w", err)
		}
	}
	for dst, src := range map[*domain.ObjectID]string{&b.Pending: pb.GetPending(), &b.PendingPrev: pb.GetPendingPrev()} {
		if src == "" {
			continue
		}
		id, err := domain.ParseObjectID(src)
		if err != nil {
			return domain.DepBatch{}, fmt.Errorf("decode deps batch pending head: %w", err)
		}
		*dst = id
	}
	for _, d := range pb.GetDrafts() {
		sha, err := domain.ParseObjectID(d.GetSha())
		if err != nil {
			return domain.DepBatch{}, fmt.Errorf("decode deps batch draft: %w", err)
		}
		b.Drafts = append(b.Drafts, domain.DepDraft{Sha: sha, Created: d.GetCreated()})
	}
	for _, u := range pb.GetUpdates() {
		b.Updates = append(b.Updates, decodeDepUpdate(u))
	}
	for _, u := range pb.GetRunUpdates() {
		b.RunUpdates = append(b.RunUpdates, decodeDepUpdate(u))
	}
	for _, r := range pb.GetMrVersions() {
		b.MRVersions = append(b.MRVersions, decodeDepRef(r))
	}
	for _, u := range pb.GetMrUpdates() {
		b.MRUpdates = append(b.MRUpdates, decodeDepUpdate(u))
	}
	return b, nil
}
