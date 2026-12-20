// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	kv "bnema.dev/ermite-kv"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// Traffic keys. Every bucket has one small aggregate key, and every distinct
// visitor of a bucket has one empty unique key:
//
//	traffic/a/<scope>/<d|h>/<start>                     aggregate (JSON counts and referrers)
//	traffic/u/<scope>/<d|h>/<start>/<v|c>/<hash hex>    unique visitor marker (empty value)
//
// <scope> is that of the repository (repoScope: its ID), so a rename leaves
// the keys where they are. d is a daily bucket, h an hourly one; v marks a
// view visitor, c a clone visitor. <start> is the UTC bucket start as
// 20060102T150405Z, so the keys of one repository and bucket width sort by
// time and range reads use key bounds. A scope holds no "/", so "<scope>/"
// never prefixes another repository's keys.
const (
	trafficPrefix       = "traffic/"
	trafficAggPrefix    = trafficPrefix + "a/"
	trafficUniquePrefix = trafficPrefix + "u/"
	trafficTimeLayout   = "20060102T150405Z"
	trafficDaily        = "d"
	trafficHourly       = "h"
)

const trafficUniqueCap = 10000

// trafficUniqueGrace is how long after its bucket ends Prune keeps the unique
// markers; buffered hits of a closed bucket land well within it.
const trafficUniqueGrace = time.Hour

// trafficPruneBatch bounds the deletes of one unique-marker prune batch
// (under 170 bytes each, about 1.7 MB).
const trafficPruneBatch = 10000
const trafficReferrerCap = 50
const trafficReferrerMaxLen = 253

// trafficBatchBudget bounds the encoded ops of one Record sub-batch, well
// under the 16 MiB ermite-kv batch limit. Record adds a hit to a sub-batch
// only when the sub-batch stays within the budget assuming the hit's worst
// case (see trafficWrite.cost), so a sub-batch exceeds it only when its first
// hit alone does, which needs a repository record of several MiB.
const trafficBatchBudget = 4 << 20

// trafficAggregateMaxBytes bounds one encoded aggregate put, key included:
// six uint64 counters and Partial (about 200 bytes of JSON), plus at most 50
// referrers of at most 253 bytes with a uint64 count (about 14 KB), plus a key
// of about 60 bytes (the scope of an ID of domain.NewRepoID). TestTrafficAggregateBound
// checks it.
const trafficAggregateMaxBytes = 16 << 10

// Traffic stores small aggregate bucket records and one key per unique visitor.
type Traffic struct{ db *kv.DB }

var _ ports.TrafficStore = (*Traffic)(nil)

// Traffic returns a traffic store valid until the Store is closed.
func (s *Store) Traffic() *Traffic { return &Traffic{db: s.db} }

// trafficAggregate is the stored value of an aggregate key. The bucket start
// lives in the key.
type trafficAggregate struct {
	domain.TrafficCounts
	Referrers map[string]uint64 `json:",omitempty"`
}

func trafficAggRepoPrefix(sc repoScope) string { return sc.prefix(trafficAggPrefix) }

func trafficAggKindPrefix(sc repoScope, width string) string {
	return trafficAggRepoPrefix(sc) + width + "/"
}

func trafficAggKey(sc repoScope, width string, start time.Time) string {
	return trafficAggKindPrefix(sc, width) + start.UTC().Format(trafficTimeLayout)
}

func trafficUniqueRepoPrefix(sc repoScope) string { return sc.prefix(trafficUniquePrefix) }

// trafficUniqueBucketPrefix prefixes every unique key of one bucket.
func trafficUniqueBucketPrefix(sc repoScope, width string, start time.Time) string {
	return trafficUniqueRepoPrefix(sc) + width + "/" + start.UTC().Format(trafficTimeLayout) + "/"
}

func trafficUniqueKey(sc repoScope, h domain.TrafficHit, width string, start time.Time) string {
	kind := "v"
	if h.Kind == domain.TrafficClone {
		kind = "c"
	}
	return trafficUniqueBucketPrefix(sc, width, start) + kind + "/" + hex.EncodeToString(h.VisitorHash[:])
}

// trafficBound returns the key of the first bucket starting at or after t, so
// that [trafficBound(from), trafficBound(to)) selects starts in [from, to).
// Bucket starts are whole seconds, so t is rounded up to a whole second.
func trafficBound(sc repoScope, width string, t time.Time) string {
	if s := t.Truncate(time.Second); !s.Equal(t) {
		t = s.Add(time.Second)
	}
	return trafficAggKey(sc, width, t)
}

// parseTrafficAggKey splits an aggregate key into scope, width and start.
func parseTrafficAggKey(key string) (repoScope, string, time.Time, error) {
	parts := strings.Split(strings.TrimPrefix(key, trafficAggPrefix), "/")
	if len(parts) != 3 || !strings.HasPrefix(parts[0], repoScopeMarker) {
		return "", "", time.Time{}, fmt.Errorf("malformed traffic key %q", key)
	}
	start, err := time.Parse(trafficTimeLayout, parts[2])
	if err != nil {
		return "", "", time.Time{}, fmt.Errorf("traffic key %q: %w", key, err)
	}
	return repoScope(parts[0]), parts[1], start, nil
}

// Record merges hits into UTC daily and hourly buckets. A hit with a
// repository ID is counted for the repository of that ID, under whatever name
// it has now (renamed since the hit was admitted), and discarded when it is
// gone. A hit without one is counted for the repository of its name: it is
// discarded when there is none, and when it was admitted before the current
// repository record was created (At before its CreatedAt), for it belongs to
// a deleted repository of the same name. Each sub-batch guards the record
// it checked that on (guardRepoItem). Invalid hits reject the whole call
// before any write. Hits are written in order in sub-batches of at most about
// trafficBatchBudget bytes; each sub-batch is atomic, keeps both buckets of a
// hit together and guards the repository record it checked, but an error
// leaves earlier sub-batches recorded. Visitors are deduplicated only until
// Prune drops a bucket's unique keys (1 hour after it ends); a later hit for
// that bucket counts its visitor again.
func (t *Traffic) Record(ctx context.Context, hits []domain.TrafficHit) error {
	return t.record(ctx, hits, true)
}

// ImportHistory is Record without the creation-time fence: it keeps hits
// dated before their repository was created. It is for development fixtures
// that backfill synthetic history; servers must use Record. Like Record, it
// counts visitors of a bucket whose unique keys were pruned again.
func (t *Traffic) ImportHistory(ctx context.Context, hits []domain.TrafficHit) error {
	return t.record(ctx, hits, false)
}

func (t *Traffic) record(ctx context.Context, hits []domain.TrafficHit, fence bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, h := range hits {
		if h.Repo.IsZero() || (h.Kind != domain.TrafficView && h.Kind != domain.TrafficClone) || h.At.IsZero() {
			return fmt.Errorf("traffic hit: %w", domain.ErrInvalid)
		}
	}
	for len(hits) > 0 {
		n, err := t.recordPrefix(ctx, hits, fence)
		if err != nil {
			return err
		}
		hits = hits[n:]
	}
	return nil
}

// recordPrefix applies the longest prefix of hits that fits one sub-batch and
// returns its length, retrying on write conflicts.
func (t *Traffic) recordPrefix(ctx context.Context, hits []domain.TrafficHit, fence bool) (int, error) {
	for range repoMutationTries {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		w := newTrafficWrite(t.db.Snapshot(ctx), fence)
		n, err := w.addHits(ctx, hits)
		if err != nil {
			return 0, err
		}
		if err := w.finish(); err != nil {
			return 0, err
		}
		if w.b.Len() == 0 {
			return n, nil
		}
		if _, err := t.db.Apply(ctx, &w.b); err != nil {
			if errors.Is(err, kv.ErrConflict) {
				continue
			}
			return 0, err
		}
		return n, nil
	}
	return 0, domain.ErrConflict
}

// trafficRepo caches one repository read of a sub-batch: its keys are named
// by the scope of that record, which the sub-batch guards under its name.
type trafficRepo struct {
	name      domain.RepoName
	item      kv.Item
	exists    bool
	sc        repoScope
	createdAt time.Time
	guarded   bool
}

// trafficWrite builds one Record sub-batch from a single snapshot. Every
// aggregate it touches is version-guarded, and every unique key is written in
// the same batch as its aggregate, so a concurrent writer of the same bucket
// makes the batch conflict instead of counting a visitor twice.
type trafficWrite struct {
	snap    *kv.Snapshot
	fence   bool
	b       kv.Batch
	bytes   int
	repos   map[string]*trafficRepo // by "id:<ID>" or "name:<name>"
	aggs    map[string]*trafficAggregate
	uniques map[string]bool
}

func newTrafficWrite(snap *kv.Snapshot, fence bool) *trafficWrite {
	return &trafficWrite{snap: snap, fence: fence, repos: map[string]*trafficRepo{}, aggs: map[string]*trafficAggregate{}, uniques: map[string]bool{}}
}

// addHits adds hits until the next one could overflow the budget and returns
// how many were consumed. The first hit is always taken so Record progresses.
func (w *trafficWrite) addHits(ctx context.Context, hits []domain.TrafficHit) (int, error) {
	for i, h := range hits {
		r, err := w.repo(ctx, h)
		if err != nil {
			return 0, err
		}
		if !r.exists || (w.fence && h.RepoID == "" && h.At.Before(r.createdAt)) {
			continue
		}
		cost := w.cost(h, r)
		if i > 0 && w.bytes+cost > trafficBatchBudget {
			return i, nil
		}
		w.bytes += cost
		if !r.guarded {
			guardRepoItem(&w.b, r.name, r.sc, r.item)
			r.guarded = true
		}
		if err := w.add(ctx, r.sc, h); err != nil {
			return 0, err
		}
	}
	return len(hits), nil
}

// repo reads and caches the repository record of the hit from the snapshot:
// by its ID when it has one, else by its name.
func (w *trafficWrite) repo(ctx context.Context, h domain.TrafficHit) (*trafficRepo, error) {
	if h.RepoID != "" {
		return w.repoByID(ctx, h.RepoID)
	}
	name := h.Repo
	cacheKey := "name:" + name.String()
	if r := w.repos[cacheKey]; r != nil {
		return r, nil
	}
	item, ok := w.snap.Get(ctx, repoKey(name))
	r := &trafficRepo{name: name, item: item, exists: ok}
	if ok {
		repo, err := decodeRepo(item.Value)
		if err != nil {
			return nil, fmt.Errorf("traffic repository %q: %w", name, err)
		}
		if repo.ID == "" {
			return nil, fmt.Errorf("traffic repository %q: %w: no ID", name, domain.ErrInvalid)
		}
		r.createdAt, r.sc = repo.CreatedAt, scopeOf(repo.ID)
		r.exists = !repoFenced(ctx, w.snap, r.sc) // being deleted: its hits are dropped
	}
	w.repos[cacheKey] = r
	return r, nil
}

// repoByID reads and caches the repository record of ID id: missing, or being
// deleted, its hits are dropped.
func (w *trafficWrite) repoByID(ctx context.Context, id domain.RepoID) (*trafficRepo, error) {
	cacheKey := "id:" + string(id)
	if r := w.repos[cacheKey]; r != nil {
		return r, nil
	}
	r := &trafficRepo{}
	sc, name, item, err := repoRecordOf(ctx, w.snap, id)
	switch {
	case errors.Is(err, domain.ErrNotFound):
	case err != nil:
		return nil, fmt.Errorf("traffic repository %s: %w", id, err)
	default:
		*r = trafficRepo{name: name, item: item, exists: true, sc: sc}
	}
	w.repos[cacheKey] = r
	return r, nil
}

// cost is an upper bound on the encoded bytes h adds to the sub-batch: the
// repository guard the first time, an aggregate put per bucket not yet in the
// sub-batch, and a unique key put per bucket unless it is already pending.
func (w *trafficWrite) cost(h domain.TrafficHit, r *trafficRepo) int {
	n := 0
	if !r.guarded {
		n += putSize(len(repoKey(r.name)), len(r.item.Value))
	}
	for _, width := range []string{trafficDaily, trafficHourly} {
		start := trafficStart(h.At, width)
		if w.aggs[trafficAggKey(r.sc, width, start)] == nil {
			n += trafficAggregateMaxBytes
		}
		if !isBotView(h) {
			if key := trafficUniqueKey(r.sc, h, width, start); !w.uniques[key] {
				n += putSize(len(key), 0)
			}
		}
	}
	return n
}

// putSize is the encoded size of a put in an ermite-kv batch: an op byte and
// two uvarint length-prefixed byte strings.
func putSize(key, value int) int { return 1 + uvarintSize(key) + key + uvarintSize(value) + value }

func uvarintSize(v int) int {
	n := 1
	for ; v >= 0x80; v >>= 7 {
		n++
	}
	return n
}

// trafficWidthSize is the duration of a bucket of width.
func trafficWidthSize(width string) time.Duration {
	if width == trafficDaily {
		return 24 * time.Hour
	}
	return time.Hour
}

func trafficStart(at time.Time, width string) time.Time {
	return at.UTC().Truncate(trafficWidthSize(width))
}

func isBotView(h domain.TrafficHit) bool { return h.Kind == domain.TrafficView && h.Bot }

// add merges h into its daily and hourly aggregates and unique keys, under
// the scope sc of its repository.
func (w *trafficWrite) add(ctx context.Context, sc repoScope, h domain.TrafficHit) error {
	for _, width := range []string{trafficDaily, trafficHourly} {
		start := trafficStart(h.At, width)
		agg, err := w.aggregate(ctx, trafficAggKey(sc, width, start))
		if err != nil {
			return err
		}
		if isBotView(h) {
			agg.Bots++
			continue
		}
		w.countVisitor(ctx, agg, h, trafficUniqueKey(sc, h, width, start))
		if width == trafficDaily {
			agg.addReferrer(h.ReferrerDomain)
		}
	}
	return nil
}

// aggregate returns the pending aggregate of key, loading and guarding it on first use.
func (w *trafficWrite) aggregate(ctx context.Context, key string) (*trafficAggregate, error) {
	if agg := w.aggs[key]; agg != nil {
		return agg, nil
	}
	agg := &trafficAggregate{}
	item, ok := w.snap.Get(ctx, []byte(key))
	if ok {
		if err := json.Unmarshal(item.Value, agg); err != nil {
			return nil, fmt.Errorf("decode traffic %s: %w", key, err)
		}
		w.b.RequireVersion([]byte(key), item.Version)
	} else {
		w.b.RequireAbsent([]byte(key))
	}
	w.aggs[key] = agg
	return agg, nil
}

// countVisitor counts a view or clone and, for a visitor new to the bucket,
// writes its unique key and counts it, until the cap marks the bucket Partial.
func (w *trafficWrite) countVisitor(ctx context.Context, agg *trafficAggregate, h domain.TrafficHit, key string) {
	count := &agg.ViewUniques
	if h.Kind == domain.TrafficClone {
		count = &agg.CloneUniques
		agg.Clones++
	} else {
		agg.Views++
	}
	if w.uniques[key] {
		return
	}
	if _, ok := w.snap.Get(ctx, []byte(key)); ok {
		return
	}
	if *count >= trafficUniqueCap {
		agg.Partial = true
		return
	}
	w.b.Put([]byte(key), nil)
	w.uniques[key] = true
	*count++
}

// addReferrer counts an already-normalized referrer domain. The port may be
// called without the HTTP normalization path, so arbitrary strings are ignored.
// The first trafficReferrerCap domains are kept; later new domains are dropped.
func (agg *trafficAggregate) addReferrer(host string) {
	if host == "" || len(host) > trafficReferrerMaxLen || domain.ReferrerDomain("https://"+host, "") != host {
		return
	}
	if agg.Referrers == nil {
		agg.Referrers = map[string]uint64{}
	}
	if _, ok := agg.Referrers[host]; ok || len(agg.Referrers) < trafficReferrerCap {
		agg.Referrers[host]++
	}
}

// finish encodes the pending aggregates into the batch.
func (w *trafficWrite) finish() error {
	for key, agg := range w.aggs {
		value, err := json.Marshal(agg)
		if err != nil {
			return err
		}
		w.b.Put([]byte(key), value)
	}
	return nil
}

// Daily returns the stored daily buckets of the repository of ID id with
// start in [from, to), oldest first; none for an ID no repository has.
func (t *Traffic) Daily(ctx context.Context, id domain.RepoID, from, to time.Time) ([]domain.TrafficBucket, error) {
	return t.buckets(ctx, id, trafficDaily, from, to)
}

// Hourly returns the stored hourly buckets of the repository of ID id with
// start in [from, to), oldest first; none for an ID no repository has.
func (t *Traffic) Hourly(ctx context.Context, id domain.RepoID, from, to time.Time) ([]domain.TrafficBucket, error) {
	return t.buckets(ctx, id, trafficHourly, from, to)
}

func (t *Traffic) buckets(ctx context.Context, id domain.RepoID, width string, from, to time.Time) ([]domain.TrafficBucket, error) {
	snap := t.db.Snapshot(ctx)
	sc, _, found, err := liveScope(ctx, snap, id)
	if err != nil || !found {
		return nil, err
	}
	var buckets []domain.TrafficBucket
	err = scanTrafficRange(ctx, snap, sc, width, from, to, func(b domain.TrafficBucket) {
		buckets = append(buckets, b)
	})
	return buckets, err
}

// scanTrafficRange decodes the aggregates of one repository and width with a
// start in [from, to), oldest first, reading only keys inside those bounds.
func scanTrafficRange(ctx context.Context, snap *kv.Snapshot, sc repoScope, width string, from, to time.Time, fn func(domain.TrafficBucket)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !from.Before(to) {
		return nil
	}
	for key, item := range snap.Range(ctx, []byte(trafficBound(sc, width, from)), []byte(trafficBound(sc, width, to))) {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, _, start, err := parseTrafficAggKey(string(key))
		if err != nil {
			return err
		}
		var agg trafficAggregate
		if err := json.Unmarshal(item.Value, &agg); err != nil {
			return fmt.Errorf("decode traffic %s: %w", key, err)
		}
		fn(domain.TrafficBucket{Start: start, TrafficCounts: agg.TrafficCounts, Referrers: agg.Referrers})
	}
	return ctx.Err()
}

// trafficScopes lists the scopes with aggregates, in byte order of scope+"/".
// It seeks past each scope's keys, so its cost grows with the number of
// repositories, not of buckets.
func trafficScopes(ctx context.Context, snap *kv.Snapshot) ([]repoScope, error) {
	var scopes []repoScope
	start := trafficAggPrefix
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var next string
		for key := range snap.Range(ctx, []byte(start), []byte(trafficAggPrefix+"\xff")) {
			next = string(key)
			break
		}
		if next == "" {
			return scopes, nil
		}
		// A segment that is not a scope belongs to no repository: keys left
		// under a name the re-key did not move (rekeyOrphans). Skip them.
		seg, _, _ := strings.Cut(strings.TrimPrefix(next, trafficAggPrefix), "/")
		start = trafficAggPrefix + seg + "/\xff"
		if !strings.HasPrefix(seg, repoScopeMarker) {
			continue
		}
		sc, _, _, err := parseTrafficAggKey(next)
		if err != nil {
			return nil, err
		}
		scopes = append(scopes, sc)
	}
}

// Summaries sums daily buckets in [from, to), ordered by repository name. The
// repository of a scope is named through the repo/ records of the same
// snapshot: the traffic of a scope no repository has is skipped, and a repo/
// record that does not decode is logged and its traffic skipped.
// Unique counts are sums of daily uniques, not window-wide distinct visitors.
func (t *Traffic) Summaries(ctx context.Context, from, to time.Time) ([]domain.TrafficSummary, error) {
	return t.summaries(ctx, trafficDaily, from, to)
}

// HourlySummaries sums hourly buckets, without referrers, for short windows.
func (t *Traffic) HourlySummaries(ctx context.Context, from, to time.Time) ([]domain.TrafficSummary, error) {
	return t.summaries(ctx, trafficHourly, from, to)
}

func (t *Traffic) summaries(ctx context.Context, width string, from, to time.Time) ([]domain.TrafficSummary, error) {
	snap := t.db.Snapshot(ctx)
	scopes, err := trafficScopes(ctx, snap)
	if err != nil {
		return nil, err
	}
	var names map[repoScope]domain.RepoName
	if len(scopes) > 0 {
		var bad []badRepoRecord
		if names, bad, err = repoNamesByScope(ctx, snap, trafficAggPrefix); err != nil {
			return nil, err
		}
		warnBadRepoRecords(ctx, "traffic summaries", bad)
	}
	result := make([]domain.TrafficSummary, 0, len(scopes))
	for _, sc := range scopes {
		repo, ok := names[sc]
		if !ok {
			continue
		}
		row := domain.TrafficSummary{Repo: repo, Referrers: map[string]uint64{}}
		found := false
		err := scanTrafficRange(ctx, snap, sc, width, from, to, func(b domain.TrafficBucket) {
			found = true
			addTrafficCounts(&row.TrafficCounts, b.TrafficCounts)
			for host, n := range b.Referrers {
				row.Referrers[host] += n
			}
		})
		if err != nil {
			return nil, err
		}
		if found {
			result = append(result, row)
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Repo.String() < result[j].Repo.String() })
	return result, nil
}

func addTrafficCounts(a *domain.TrafficCounts, b domain.TrafficCounts) {
	a.Views += b.Views
	a.ViewUniques += b.ViewUniques
	a.Clones += b.Clones
	a.CloneUniques += b.CloneUniques
	a.Bots += b.Bots
	a.Partial = a.Partial || b.Partial
}

// Prune removes buckets starting strictly before now minus their retention:
// 90 days for daily buckets and 48 hours for hourly buckets. A version guard
// skips a bucket updated concurrently; the next Prune retries it. It also
// deletes the unique keys of every bucket that ended at least
// trafficUniqueGrace before now, in bounded batches; aggregates keep their
// unique counts. Unique keys left by an interrupted unique prune are deleted
// with their bucket, in one batch of at most 2 × 10,000 deletes (about 3.4 MB).
// It returns the number of aggregate buckets deleted.
func (t *Traffic) Prune(ctx context.Context, now time.Time) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	snap := t.db.Snapshot(ctx)
	scopes, err := trafficScopes(ctx, snap)
	if err != nil {
		return 0, err
	}
	done := 0
	retention := map[string]time.Duration{trafficDaily: 90 * 24 * time.Hour, trafficHourly: 48 * time.Hour}
	for _, sc := range scopes {
		for _, width := range []string{trafficDaily, trafficHourly} {
			n, err := t.pruneRange(ctx, snap, sc, width, now.Add(-retention[width]))
			done += n
			if err != nil {
				return done, err
			}
			if err := t.pruneUniques(ctx, snap, sc, width, now); err != nil {
				return done, err
			}
		}
	}
	return done, nil
}

// pruneRange deletes the buckets of one scope and width starting before cutoff.
func (t *Traffic) pruneRange(ctx context.Context, snap *kv.Snapshot, sc repoScope, width string, cutoff time.Time) (int, error) {
	done := 0
	start := trafficAggKindPrefix(sc, width)
	for key, item := range snap.Range(ctx, []byte(start), []byte(trafficBound(sc, width, cutoff))) {
		if err := ctx.Err(); err != nil {
			return done, err
		}
		_, _, bucket, err := parseTrafficAggKey(string(key))
		if err != nil {
			return done, err
		}
		var b kv.Batch
		b.RequireVersion(key, item.Version)
		b.Delete(key)
		for ukey := range snap.Prefix(ctx, []byte(trafficUniqueBucketPrefix(sc, width, bucket))) {
			b.Delete(ukey)
		}
		if _, err := t.db.Apply(ctx, &b); err != nil {
			if errors.Is(err, kv.ErrConflict) {
				continue
			}
			return done, err
		}
		done++
	}
	return done, nil
}

// pruneUniques deletes the unique keys of one scope and width whose
// bucket ended at least trafficUniqueGrace before now, in batches of at most
// trafficPruneBatch deletes. A closed bucket past its grace gets no writes, so
// the deletes need no guard.
func (t *Traffic) pruneUniques(ctx context.Context, snap *kv.Snapshot, sc repoScope, width string, now time.Time) error {
	// Starts at or before last qualify. Every key of bucket last starts with
	// "<last>/", and '0' follows '/', so "<last>0" bounds them all.
	last := now.Add(-trafficWidthSize(width) - trafficUniqueGrace).Truncate(time.Second)
	kind := trafficUniqueRepoPrefix(sc) + width + "/"
	end := kind + last.UTC().Format(trafficTimeLayout) + "0"
	var b kv.Batch
	apply := func() error {
		if b.Len() == 0 {
			return nil
		}
		_, err := t.db.Apply(ctx, &b)
		b.Reset()
		return err
	}
	for key := range snap.Range(ctx, []byte(kind), []byte(end)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.Delete(key)
		if b.Len() >= trafficPruneBatch {
			if err := apply(); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return apply()
}
