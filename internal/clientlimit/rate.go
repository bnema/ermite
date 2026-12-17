// SPDX-License-Identifier: AGPL-3.0-or-later

package clientlimit

import (
	"container/list"
	"context"
	"math"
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
	buckets   map[string]*list.Element
	lastSweep time.Time
	recency   list.List // most recently used first
}

type bucket struct {
	key    string
	tokens float64
	last   time.Time // when tokens was computed
	// refused counts the requests refused since the last report, reported
	// the time of that report.
	refused     int
	reported    time.Time
	lastRefusal time.Time
}

var _ ports.RequestLimiter = (*RateLimiter)(nil)

// NewRateLimiter builds a limiter of rate requests per second with bursts of
// burst requests. rate must be positive and burst at least 1. now defaults to
// time.Now.
func NewRateLimiter(rate float64, burst int, now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{now: now, rate: rate, burst: float64(max(burst, 1)), buckets: make(map[string]*list.Element)}
}

// Allow takes one request from the bucket of addr. When the bucket is empty
// the request is refused, retryAfter is when the next one is allowed (at
// least a second), and refused is the number of requests refused since the
// last report when it is time to report them (at most once per
// rateReportInterval and client), zero otherwise.
func (l *RateLimiter) Allow(_ context.Context, addr string) ports.RateDecision {
	key := Key(addr)
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) >= rateSweepInterval {
		l.sweep(now)
	}
	elem := l.buckets[key]
	var b *bucket
	if elem != nil {
		b = elem.Value.(*bucket)
		l.refill(b, now)
		l.recency.MoveToFront(elem)
	} else if len(l.buckets) == maxTracked {
		// Reuse the oldest bucket and its list element at capacity.
		elem = l.recency.Back()
		b = elem.Value.(*bucket)
		delete(l.buckets, b.key)
		*b = bucket{key: key, tokens: l.burst, last: now}
		l.recency.MoveToFront(elem)
		l.buckets[key] = elem
	} else {
		b = &bucket{key: key, tokens: l.burst, last: now}
		l.buckets[key] = l.recency.PushFront(b)
	}
	if b.tokens >= 1 {
		b.tokens--
		return ports.RateDecision{Allowed: true}
	}
	b.expireRefusals(now)
	b.refused++
	if now.After(b.lastRefusal) || b.lastRefusal.IsZero() {
		b.lastRefusal = now
	}
	d := ports.RateDecision{
		RetryAfter: time.Duration(math.Ceil(min(max((1-b.tokens)/l.rate, 1), maxRetryAfter))) * time.Second,
		Key:        key,
	}
	if b.reported.IsZero() || now.Sub(b.reported) >= rateReportInterval {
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

// expireRefusals drops counts after a full reporting interval of inactivity.
func (b *bucket) expireRefusals(now time.Time) {
	if now.Sub(b.lastRefusal) >= rateReportInterval {
		b.refused = 0
	}
}

// sweep drops full buckets that carry no live reporting state. The caller holds mu.
func (l *RateLimiter) sweep(now time.Time) {
	l.lastSweep = now
	for key, elem := range l.buckets {
		b := elem.Value.(*bucket)
		b.expireRefusals(now)
		if b.refused != 0 || (!b.reported.IsZero() && now.Sub(b.reported) < rateReportInterval) {
			continue
		}
		elapsed := max(now.Sub(b.last), 0)
		if b.tokens+elapsed.Seconds()*l.rate >= l.burst {
			delete(l.buckets, key)
			l.recency.Remove(elem)
		}
	}
}
