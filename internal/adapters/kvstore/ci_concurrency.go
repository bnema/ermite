// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	kv "bnema.dev/ermite-kv"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Key layout of the concurrency groups:
//
//	concur/<scope>/<key(group)>    CIConcurrencyRecord (running and pending entry)
//	concurmark/<scope>/<escaped key(group)>/<run>/<attempt>/<job id>
//	                               CIConcurrencyMark, written in the same batch
//	autoconcur/<scope>/<group>, autoconcurmark/<scope>/<escaped group>/...
//	                               the same for the server's implicit groups
//
// <scope> is that of the repository (repoScope). The group key disappears only
// when both the record and its marks are empty. The prefixes are removed with
// their repository (repoDataFamilies).
const (
	implicitConcurPrefix = "autoconcur/"
	implicitMarkPrefix   = "autoconcurmark/"
	concurPrefix         = "concur/"
	concurMarkPrefixAll  = "concurmark/"
)

// updateConcurrencyTries bounds the retries of UpdateConcurrency under
// contention.
const updateConcurrencyTries = 32

func concurKey(sc repoScope, group string) []byte {
	return []byte(sc.prefix(concurPrefix) + domain.ConcurrencyKey(group))
}

var concurrencyStates = []struct {
	d domain.CIConcurrencyState
	p storagepb.CIConcurrencyState
}{
	{domain.CIConcurrencyPending, storagepb.CIConcurrencyState_CI_CONCURRENCY_STATE_PENDING},
	{domain.CIConcurrencyHolding, storagepb.CIConcurrencyState_CI_CONCURRENCY_STATE_HOLDING},
}

// markStates are the states a mark may hold on top of concurrencyStates.
var markStates = append(slices.Clone(concurrencyStates), []struct {
	d domain.CIConcurrencyState
	p storagepb.CIConcurrencyState
}{
	{domain.CIConcurrencyReplaced, storagepb.CIConcurrencyState_CI_CONCURRENCY_STATE_REPLACED},
}...)

func encodeConcurrency(c domain.CIConcurrency) *storagepb.CIConcurrency {
	if c == (domain.CIConcurrency{}) {
		return nil
	}
	out := &storagepb.CIConcurrency{Implicit: c.Implicit, Group: c.Group, Cancel: c.Cancel, Evaluated: c.Evaluated, FromRun: c.FromRun, Preempted: c.Preempted, QueueMax: c.Max}
	for _, e := range concurrencyStates {
		if e.d == c.State {
			out.State = e.p
		}
	}
	return out
}

func decodeConcurrency(pb *storagepb.CIConcurrency) domain.CIConcurrency {
	if pb == nil {
		return domain.CIConcurrency{}
	}
	c := domain.CIConcurrency{Implicit: pb.GetImplicit(), Group: pb.GetGroup(), Cancel: pb.GetCancel(), Evaluated: pb.GetEvaluated(), FromRun: pb.GetFromRun(), Preempted: pb.GetPreempted(), Max: pb.GetQueueMax()}
	for _, e := range concurrencyStates {
		if e.p == pb.GetState() {
			c.State = e.d
		}
	}
	return c
}

func encodeConcurrencyEntry(e *domain.CIConcurrencyEntry) *storagepb.CIConcurrencyEntry {
	if e == nil {
		return nil
	}
	return &storagepb.CIConcurrencyEntry{Implicit: e.Implicit, RunId: e.RunID, Attempt: e.Attempt, JobId: e.JobID, Cancel: e.Cancel, Canceling: e.Canceling, QueueMax: e.Max}
}

// encodeConcurrencyRecord writes the waiting entries to queue, and the head of
// the line to pending too, for a binary that predates queue (a downgrade).
func encodeConcurrencyRecord(r domain.CIConcurrencyRecord) []byte {
	pb := &storagepb.CIConcurrencyRecord{Running: encodeConcurrencyEntry(r.Running)}
	for i := range r.Pending {
		pb.Queue = append(pb.Queue, encodeConcurrencyEntry(&r.Pending[i]))
	}
	if len(r.Pending) > 0 {
		pb.Pending = encodeConcurrencyEntry(&r.Pending[0])
	}
	return mustMarshal(pb)
}

func decodeConcurrencyRecord(val []byte) (domain.CIConcurrencyRecord, error) {
	var pb storagepb.CIConcurrencyRecord
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.CIConcurrencyRecord{}, fmt.Errorf("decode concurrency group: %w", err)
	}
	rec := domain.CIConcurrencyRecord{Running: decodeConcurrencyEntry(pb.GetRunning())}
	for _, q := range pb.GetQueue() {
		rec.Pending = append(rec.Pending, *decodeConcurrencyEntry(q))
	}
	// A record stored before queue: max holds its only waiting entry in pending.
	if p := decodeConcurrencyEntry(pb.GetPending()); p != nil && len(rec.Pending) == 0 {
		rec.Pending = []domain.CIConcurrencyEntry{*p}
	}
	return rec, nil
}

func decodeConcurrencyEntry(pb *storagepb.CIConcurrencyEntry) *domain.CIConcurrencyEntry {
	if pb == nil {
		return nil
	}
	return &domain.CIConcurrencyEntry{Implicit: pb.GetImplicit(), RunID: pb.GetRunId(), Attempt: pb.GetAttempt(), JobID: pb.GetJobId(), Cancel: pb.GetCancel(), Canceling: pb.GetCanceling(), Max: pb.GetQueueMax()}
}

// concurMarkPrefix is where the marks of a group are: the group key is escaped,
// so that the marks of "a" never fall under the prefix of "a/b".
func concurMarkPrefix(sc repoScope, group string) string {
	return sc.prefix(concurMarkPrefixAll) + url.PathEscape(domain.ConcurrencyKey(group)) + "/"
}

// concurKeys are the record key and the mark prefix of a group.
func concurKeys(sc repoScope, group string, implicit bool) ([]byte, string) {
	if implicit {
		return []byte(sc.prefix(implicitConcurPrefix) + group), sc.prefix(implicitMarkPrefix) + url.PathEscape(group) + "/"
	}
	return concurKey(sc, group), concurMarkPrefix(sc, group)
}

func encodeConcurrencyMark(m domain.CIConcurrencyMark) []byte {
	pb := &storagepb.CIConcurrencyMark{Entry: encodeConcurrencyEntry(&m.Entry), Group: m.Group}
	for _, e := range markStates {
		if e.d == m.State {
			pb.State = e.p
		}
	}
	if m.State == domain.CIConcurrencyRejected {
		pb.State, pb.QueueFull = storagepb.CIConcurrencyState_CI_CONCURRENCY_STATE_REPLACED, true
	}
	return mustMarshal(pb)
}

func decodeConcurrencyMark(val []byte) (domain.CIConcurrencyMark, error) {
	var pb storagepb.CIConcurrencyMark
	if err := proto.Unmarshal(val, &pb); err != nil {
		return domain.CIConcurrencyMark{}, fmt.Errorf("decode concurrency mark: %w", err)
	}
	m := domain.CIConcurrencyMark{Group: pb.GetGroup()}
	if e := decodeConcurrencyEntry(pb.GetEntry()); e != nil {
		m.Entry = *e
	}
	for _, e := range markStates {
		if e.p == pb.GetState() {
			m.State = e.d
		}
	}
	if m.State == domain.CIConcurrencyReplaced && pb.GetQueueFull() {
		m.State = domain.CIConcurrencyRejected
	}
	return m, nil
}

// encodeConcurrencyState is a canonical image of a group: the record, then the
// marks in key order. Two states are the same when their images are.
func encodeConcurrencyState(s domain.CIConcurrencyGroupState) []byte {
	out := encodeConcurrencyRecord(s.Record)
	for _, k := range slices.Sorted(maps.Keys(s.Marks)) {
		out = append(out, 0)
		out = append(out, k...)
		out = append(out, 0)
		out = append(out, encodeConcurrencyMark(s.Marks[k])...)
	}
	return out
}

// UpdateConcurrency reads a group with its marks, calls fn on it and stores the
// result in ONE batch: the record (key "concur/..."), every mark that changed
// ("concurmark/...", written or deleted) and, when something changed, the guard
// of the repository. The batch requires the version the record had when it was
// read (or its absence) whatever fn does, and every change rewrites the record,
// so of two transactions that read the same state only one commits; the other
// calls fn again on the new state. The group of a repository that does not
// exist is empty: fn sees it so, and a change that leaves it non-empty is
// domain.ErrNotFound.
//
// Every attempt reads the repository by its ID repoID, whatever its name: a
// repository deleted and created again under its name, before the first
// attempt or between two, is domain.ErrNotFound, and fn never sees the groups
// of the new one (nor is called for it); a rename does not stop the update.
// An empty repoID is domain.ErrInvalid.
func (c *CI) UpdateConcurrency(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, group string, fn func(*domain.CIConcurrencyGroupState) error) error {
	return c.updateConcurrency(ctx, repo, repoID, group, fn, false)
}

// UpdateImplicitConcurrency stores server groups outside the user namespace.
func (c *CI) UpdateImplicitConcurrency(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, group string, fn func(*domain.CIConcurrencyGroupState) error) error {
	return c.updateConcurrency(ctx, repo, repoID, group, fn, true)
}

//hexcheck:ignore suspicious-business-logic-in-adapter compare-and-swap loop over a record and its marks in one batch: the rule is fn, decided by the caller
func (c *CI) updateConcurrency(ctx context.Context, repo domain.RepoName, repoID domain.RepoID, group string, fn func(*domain.CIConcurrencyGroupState) error, implicit bool) error {
	if repoID == "" {
		return fmt.Errorf("%w: concurrency group update bound to no repository ID", domain.ErrInvalid)
	}
	for range updateConcurrencyTries {
		scopes := newRepoScopes(c.db)
		sc, err := scopes.scope(ctx, repoID)
		if errors.Is(err, domain.ErrNotFound) && replacedUnder(ctx, c.db, repo, repoID) {
			return err // fn never sees the groups of the repository now under the name
		}
		if errors.Is(err, domain.ErrNotFound) {
			state := domain.CIConcurrencyGroupState{Marks: map[string]domain.CIConcurrencyMark{}}
			if err := fn(&state); err != nil {
				return err
			}
			if !state.IsEmpty() {
				return domain.ErrNotFound
			}
			return nil
		}
		if err != nil {
			return err
		}
		err = c.updateConcurrencyOnce(ctx, scopes, repoID, sc, group, fn, implicit)
		if errors.Is(err, kv.ErrConflict) {
			if scopes.fenced(ctx) {
				return domain.ErrNotFound // being deleted
			}
			continue
		}
		return err
	}
	return fmt.Errorf("%w: concurrency group is busy", domain.ErrConflict)
}

// updateConcurrencyOnce is one attempt of updateConcurrency on the group of
// the repository of scope sc, read through scopes: kv.ErrConflict when the
// batch lost to another write.
//
//hexcheck:ignore suspicious-business-logic-in-adapter one compare-and-swap attempt: the rule is fn, decided by the caller
func (c *CI) updateConcurrencyOnce(ctx context.Context, scopes *repoScopes, repoID domain.RepoID, sc repoScope, group string, fn func(*domain.CIConcurrencyGroupState) error, implicit bool) error {
	key, mprefix := concurKeys(sc, group, implicit)
	read, err := c.readConcurrency(ctx, key, mprefix)
	if err != nil {
		return err
	}
	// The state as read, in bytes, before fn sees it: fn may change the
	// entries it is given in place, and a copy of the struct shares them.
	state := read.state
	before, stored := encodeConcurrencyState(state), maps.Clone(state.Marks)
	if err := fn(&state); err != nil {
		return err
	}
	var b kv.Batch
	if read.version == 0 {
		b.RequireAbsent(key)
	} else {
		b.RequireVersion(key, read.version)
	}
	// A state left as it was is not written, but the batch still holds the
	// precondition: the decision was made on the state that was read.
	if !bytes.Equal(before, encodeConcurrencyState(state)) {
		stageConcurrency(&b, key, mprefix, stored, state)
		if !state.IsEmpty() {
			if err := scopes.guard(ctx, &b, repoID); err != nil {
				return err
			}
		}
	}
	scopes.fence(&b)
	if _, err := c.db.Apply(ctx, &b); err != nil {
		if errors.Is(err, kv.ErrConflict) {
			return err
		}
		return fmt.Errorf("write concurrency group: %w", err)
	}
	return nil
}

// readGroup is a concurrency group as read, with the version of its record
// (0: absent).
type readGroup struct {
	state   domain.CIConcurrencyGroupState
	version uint64
}

// readConcurrency reads the record of a group at key, then its marks under
// mprefix: a transaction that commits in between has changed the record, and
// the batch of the caller, which requires the version read, conflicts.
func (c *CI) readConcurrency(ctx context.Context, key []byte, mprefix string) (readGroup, error) {
	var out readGroup
	if item, ok := c.db.Get(ctx, key); ok {
		rec, err := decodeConcurrencyRecord(item.Value)
		if err != nil {
			return readGroup{}, err
		}
		out.state.Record, out.version = rec, item.Version
	}
	out.state.Marks = map[string]domain.CIConcurrencyMark{}
	for _, item := range c.db.Snapshot(ctx).Prefix(ctx, []byte(mprefix)) {
		m, err := decodeConcurrencyMark(item.Value)
		if err != nil {
			return readGroup{}, err
		}
		out.state.Marks[m.Entry.Key()] = m
	}
	return out, nil
}

// stageConcurrency stages the change of a group from the marks stored to
// state: the marks that changed or went, and the record, removed with the
// group when it is empty, rewritten otherwise even if equal (it is the
// version gate).
func stageConcurrency(b *kv.Batch, key []byte, mprefix string, stored map[string]domain.CIConcurrencyMark, state domain.CIConcurrencyGroupState) {
	for k, m := range state.Marks {
		if old, ok := stored[k]; !ok || old != m {
			b.Put([]byte(mprefix+k), encodeConcurrencyMark(m))
		}
	}
	for k := range stored {
		if _, ok := state.Marks[k]; !ok {
			b.Delete([]byte(mprefix + k))
		}
	}
	if state.IsEmpty() {
		b.Delete(key)
		return
	}
	b.Put(key, encodeConcurrencyRecord(state.Record))
}

// ListConcurrency returns every stored group with its marks. The repository
// of a group is named through the repo/ records of the same snapshot; a group
// of an ID that no repository has is skipped.
func (c *CI) ListConcurrency(ctx context.Context) ([]ports.CIConcurrencyGroup, error) {
	type id struct {
		sc       repoScope
		group    string
		implicit bool
	}
	implicit := false
	snap := c.db.Snapshot(ctx)
	names, bad, err := repoNamesByScope(ctx, snap, concurPrefix, implicitConcurPrefix)
	if err != nil {
		return nil, err
	}
	warnBadRepoRecords(ctx, "concurrency groups", bad)
	byID := map[id]*ports.CIConcurrencyGroup{}
	get := func(sc repoScope, group string) *ports.CIConcurrencyGroup {
		repo, ok := names[sc]
		if !ok {
			return nil // no repository has that ID
		}
		g, ok := byID[id{sc, group, implicit}]
		if !ok {
			g = &ports.CIConcurrencyGroup{Implicit: implicit, Repo: repo, RepoID: sc.id(), Group: group, State: domain.CIConcurrencyGroupState{Marks: map[string]domain.CIConcurrencyMark{}}}
			byID[id{sc, group, implicit}] = g
		}
		return g
	}
	for _, namespace := range []bool{false, true} {
		implicit = namespace
		prefix, markPrefix := concurPrefix, concurMarkPrefixAll
		if implicit {
			prefix, markPrefix = implicitConcurPrefix, implicitMarkPrefix
		}
		for key, item := range snap.Prefix(ctx, []byte(prefix)) {
			sc, group, ok := cutScope(key, prefix)
			if !ok {
				continue
			}
			g := get(sc, group)
			if g == nil {
				continue
			}
			rec, err := decodeConcurrencyRecord(item.Value)
			if err != nil {
				return nil, err
			}
			g.State.Record = rec
		}
		for key, item := range snap.Prefix(ctx, []byte(markPrefix)) {
			sc, rest, ok := cutScope(key, markPrefix)
			if !ok {
				continue
			}
			escaped, _, ok := strings.Cut(rest, "/")
			if !ok {
				continue
			}
			group, err := url.PathUnescape(escaped)
			if err != nil {
				continue
			}
			g := get(sc, group)
			if g == nil {
				continue
			}
			m, err := decodeConcurrencyMark(item.Value)
			if err != nil {
				return nil, err
			}
			g.State.Marks[m.Entry.Key()] = m
		}
	}
	out := make([]ports.CIConcurrencyGroup, 0, len(byID))
	for _, g := range byID {
		out = append(out, *g)
	}
	return out, nil
}
