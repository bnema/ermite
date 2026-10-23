// SPDX-License-Identifier: AGPL-3.0-or-later

package clientlimit

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	"bnema.dev/ermite/internal/ports"
)

// RateLimiter defaults.
const (
	// rateSweepInterval is the least time between two sweeps of the buckets
	// that are full again, which are the same as no bucket.
	rateSweepInterval = time.Minute
	// rateReportInterval is the least time between two reports of the
	// requests refused for one client.
	rateReportInterval = time.Minute
	// maxBuckets bounds memory: when the table reaches it, the full buckets
	// are dropped and then the least recently seen tenth of the rest.
	maxBuckets = 100_000
	// maxRetryAfter bounds Retry-After, in seconds, whatever the rate.
	maxRetryAfter = 3600.0
)

// RateLimiter is a token bucket per client, in memory: a client may make
// burst requests at once, then rate per second. Clients are IPv4 addresses
// and IPv6 /64 networks (Key). It is safe for concurrent use, and O(1)
// amortized like Limiter.
type RateLimiter struct {
	now   func() time.Time
	rate  float64 // tokens per second
	burst float64

	mu        sync.Mutex
	buckets   map[string]*bucket
	lastSweep time.Time
}

type bucket struct {
	tokens float64
	last   time.Time // when tokens was computed
	// refused counts the requests refused since the last report, reported
	// the time of that report.
	refused  int
	reported time.Time
}

var _ ports.RequestLimiter = (*RateLimiter)(nil)

// NewRateLimiter builds a limiter of rate requests per second with bursts of
// burst requests. rate must be positive and burst at least 1. now defaults to
// time.Now.
func NewRateLimiter(rate float64, burst int, now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{now: now, rate: rate, burst: float64(max(burst, 1)), buckets: make(map[string]*bucket)}
}

// Allow takes one request from the bucket of addr. When the bucket is empty
// the request is refused, retryAfter is when the next one is allowed (at
// least a second), and refused is the number of requests refused since the
// last report when it is time to report them (at most once per
// rateReportInterval and client), zero otherwise.
func (l *RateLimiter) Allow(_ context.Context, addr string) ports.RateDecision {
	key := Key(addr)
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.buckets[key]
	if b == nil {
		l.maintain(now)
		b = &bucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else {
		l.refill(b, now)
	}
	if b.tokens >= 1 {
		b.tokens--
		return ports.RateDecision{Allowed: true}
	}
	b.refused++
	d := ports.RateDecision{
		RetryAfter: time.Duration(math.Ceil(min(max((1-b.tokens)/l.rate, 1), maxRetryAfter))) * time.Second,
		Key:        key,
	}
	if now.Sub(b.reported) >= rateReportInterval {
		d.Refused, b.refused, b.reported = b.refused, 0, now
	}
	return d
}

// refill adds the tokens earned since b.last. A clock that goes back adds
// none. The caller holds mu.
func (l *RateLimiter) refill(b *bucket, now time.Time) {
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens = min(l.burst, b.tokens+elapsed.Seconds()*l.rate)
		b.last = now
	}
}

// maintain keeps the table small without a pass per call: full buckets go at
// most once per rateSweepInterval, and a table at its bound is trimmed. The
// caller holds mu.
func (l *RateLimiter) maintain(now time.Time) {
	if now.Sub(l.lastSweep) >= rateSweepInterval {
		l.sweep(now)
	}
	if len(l.buckets) >= maxBuckets {
		l.sweep(now)
		l.evictOldest()
	}
}

// sweep drops the buckets that are full again: a new bucket is the same.
// It leaves the others as they are, so that evictOldest still sees when
// each was last used. The caller holds mu.
func (l *RateLimiter) sweep(now time.Time) {
	l.lastSweep = now
	for key, b := range l.buckets {
		if b.tokens+now.Sub(b.last).Seconds()*l.rate >= l.burst {
			delete(l.buckets, key)
		}
	}
}

// evictOldest drops the least recently seen buckets, enough to leave the
// table a tenth under maxBuckets. The caller holds mu.
func (l *RateLimiter) evictOldest() {
	drop := len(l.buckets) - (maxBuckets - maxBuckets/evictFraction)
	if drop <= 0 {
		return
	}
	type entry struct {
		key  string
		last time.Time
	}
	all := make([]entry, 0, len(l.buckets))
	for key, b := range l.buckets {
		all = append(all, entry{key, b.last})
	}
	slices.SortFunc(all, func(a, b entry) int { return a.last.Compare(b.last) })
	for _, e := range all[:drop] {
		delete(l.buckets, e.key)
	}
}
