// SPDX-License-Identifier: AGPL-3.0-or-later

package clientlimit_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"bnema.dev/ermite/internal/clientlimit"
)

func TestRateLimiterBurstThenRefill(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(2, 5, clk.now)

	for i := range 5 {
		assert.True(t, l.Allow(bg, "1.2.3.4").Allowed, "request %d of the burst", i)
	}
	d := l.Allow(bg, "1.2.3.4")
	assert.False(t, d.Allowed, "the burst is used up")
	assert.Equal(t, time.Second, d.RetryAfter, "at least a second")
	assert.Equal(t, "1.2.3.4", d.Key)
	assert.Equal(t, 1, d.Refused, "the first refusal is reported")

	assert.True(t, l.Allow(bg, "5.6.7.8").Allowed, "another client has its own bucket")

	clk.t = clk.t.Add(500 * time.Millisecond) // one token at 2/s
	assert.True(t, l.Allow(bg, "1.2.3.4").Allowed)
	assert.False(t, l.Allow(bg, "1.2.3.4").Allowed)

	clk.t = clk.t.Add(time.Hour)
	for range 5 {
		assert.True(t, l.Allow(bg, "1.2.3.4").Allowed, "refilled up to the burst only")
	}
	assert.False(t, l.Allow(bg, "1.2.3.4").Allowed)
}

func TestRateLimiterRetryAfterFollowsTheRate(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(0.1, 1, clk.now) // one request per 10 s
	assert.True(t, l.Allow(bg, "a").Allowed)
	d := l.Allow(bg, "a")
	assert.False(t, d.Allowed)
	assert.Equal(t, 10*time.Second, d.RetryAfter)
	clk.t = clk.t.Add(4 * time.Second)
	assert.Equal(t, 6*time.Second, l.Allow(bg, "a").RetryAfter)
	clk.t = clk.t.Add(6 * time.Second)
	assert.True(t, l.Allow(bg, "a").Allowed)
}

// Refusals are reported at most once a minute per client, with their count.
func TestRateLimiterReportsRefusalsOncePerMinute(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(0.001, 1, clk.now)
	assert.True(t, l.Allow(bg, "a").Allowed)
	assert.Equal(t, 1, l.Allow(bg, "a").Refused)
	for range 9 {
		assert.Zero(t, l.Allow(bg, "a").Refused, "not again within the minute")
	}
	clk.t = clk.t.Add(time.Minute - time.Second)
	assert.Zero(t, l.Allow(bg, "a").Refused)
	clk.t = clk.t.Add(time.Second)
	assert.Equal(t, 11, l.Allow(bg, "a").Refused, "the nine silent ones and this one")
}

func TestRateLimiterKeysIPv6Networks(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(1, 1, clk.now)
	assert.True(t, l.Allow(bg, "2001:db8:1:2::1").Allowed)
	d := l.Allow(bg, "2001:db8:1:2::ffff")
	assert.False(t, d.Allowed, "one /64 is one client")
	assert.Equal(t, "2001:db8:1:2::/64", d.Key)
	assert.True(t, l.Allow(bg, "2001:db8:1:3::1").Allowed)
	assert.True(t, l.Allow(bg, "::ffff:9.9.9.9").Allowed)
	assert.False(t, l.Allow(bg, "9.9.9.9").Allowed, "a mapped IPv4 address is the IPv4 address")
}

// Full buckets are swept: a client that went quiet costs nothing.
func TestRateLimiterSweepsFullBuckets(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(1, 10, clk.now)
	for i := range 100 {
		l.Allow(bg, fmt.Sprintf("10.0.%d.%d", i/256, i%256))
	}
	assert.Equal(t, 100, l.Tracked())
	clk.t = clk.t.Add(time.Minute) // every bucket is full again
	l.Allow(bg, "10.9.9.9")
	assert.Equal(t, 1, l.Tracked(), "only the new bucket is left")
}

// A table at its bound drops its least recently seen buckets, not the
// client that is over its limit now.
func TestRateLimiterBoundsMemory(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(1.0/3600, 1, clk.now) // buckets never refill here
	assert.True(t, l.Allow(bg, "1.1.1.1").Allowed)
	for i := range clientlimit.MaxTracked + 10 {
		clk.t = clk.t.Add(time.Microsecond)
		l.Allow(bg, fmt.Sprintf("10.%d.%d.%d", i>>16&0xff, i>>8&0xff, i&0xff))
		if i == clientlimit.MaxTracked/2 {
			assert.False(t, l.Allow(bg, "1.1.1.1").Allowed, "seen recently: kept")
		}
	}
	assert.Equal(t, clientlimit.MaxTracked, l.Tracked())
	assert.True(t, l.Allow(bg, "10.0.0.0").Allowed, "oldest evicted client gets a fresh burst")
	assert.False(t, l.Allow(bg, "1.1.1.1").Allowed, "a recently seen client keeps its empty bucket")
}

func TestRateLimiterConcurrent(t *testing.T) {
	t.Parallel()
	clk := &fakeClock{t: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)}
	l := clientlimit.NewRateLimiter(1, 50, clk.now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	allowed := 0
	for range 200 {
		wg.Go(func() {
			if l.Allow(bg, "1.2.3.4").Allowed {
				mu.Lock()
				allowed++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	assert.Equal(t, 50, allowed, "exactly the burst, however the calls interleave")
}

func TestRateLimiterRetryRoundingAndBounds(t *testing.T) {
	for _, tc := range []struct {
		rate           float64
		elapsed, retry time.Duration
	}{
		{1.0 / 3600, 0, time.Hour},
		{10000, 0, time.Second},
		{0.25, 2*time.Second - time.Millisecond, 3 * time.Second},
		{0.25, 2 * time.Second, 2 * time.Second},
		{0.25, 2*time.Second + time.Millisecond, 2 * time.Second},
	} {
		clk := &fakeClock{t: time.Unix(1000, 0)}
		l := clientlimit.NewRateLimiter(tc.rate, 1, clk.now)
		assert.True(t, l.Allow(bg, "a").Allowed)
		clk.t = clk.t.Add(tc.elapsed)
		assert.Equal(t, tc.retry, l.Allow(bg, "a").RetryAfter, "rate %g elapsed %v", tc.rate, tc.elapsed)
	}
}

func TestRateLimiterBackwardClock(t *testing.T) {
	start := time.Unix(1000, 0)
	clk := &fakeClock{t: start}
	l := clientlimit.NewRateLimiter(1, 1, clk.now)
	assert.True(t, l.Allow(bg, "a").Allowed)
	clk.t = start.Add(-time.Hour)
	assert.False(t, l.Allow(bg, "a").Allowed)
	clk.t = start
	assert.False(t, l.Allow(bg, "a").Allowed, "rewinding does not move the refill baseline")
	clk.t = start.Add(time.Second)
	assert.True(t, l.Allow(bg, "a").Allowed)
}

func TestRateLimiterSweepPreservesReporting(t *testing.T) {
	for _, pending := range []bool{false, true} {
		start := time.Unix(1000, 0)
		clk := &fakeClock{t: start}
		l := clientlimit.NewRateLimiter(1, 1, clk.now)
		l.Allow(bg, "sweep anchor")
		clk.t = start.Add(30 * time.Second)
		l.Allow(bg, "a")
		assert.Equal(t, 1, l.Allow(bg, "a").Refused)
		if pending {
			assert.Zero(t, l.Allow(bg, "a").Refused)
		}
		clk.t = start.Add(time.Minute)
		l.Allow(bg, "trigger sweep")
		assert.Equal(t, 2, l.Tracked(), "the full bucket retains its report state")
		l.Allow(bg, "a")
		assert.Zero(t, l.Allow(bg, "a").Refused)
		clk.t = start.Add(90 * time.Second)
		l.Allow(bg, "a")
		want := 2
		if pending {
			want++
		}
		assert.Equal(t, want, l.Allow(bg, "a").Refused)
	}
}

func TestRateLimiterExpiresInactiveRefusals(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	l := clientlimit.NewRateLimiter(1.0/3600, 1, clk.now)
	l.Allow(bg, "a")
	assert.Equal(t, 1, l.Allow(bg, "a").Refused)
	assert.Zero(t, l.Allow(bg, "a").Refused)
	clk.t = clk.t.Add(time.Minute)
	assert.Equal(t, 1, l.Allow(bg, "a").Refused)
}

func BenchmarkRateLimiterSaturatedAdmission(b *testing.B) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	l := clientlimit.NewRateLimiter(1.0/3600, 1, clk.now)
	keys := make([]string, clientlimit.MaxTracked+1)
	for i := range keys {
		keys[i] = fmt.Sprintf("10.%d.%d.%d", i>>16&255, i>>8&255, i&255)
	}
	for _, key := range keys[:clientlimit.MaxTracked] {
		l.Allow(bg, key)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.Allow(bg, keys[(i+clientlimit.MaxTracked)%len(keys)])
	}
}

func TestRateLimiterSweepKeepsUnreportedRefusalsAfterReportWindow(t *testing.T) {
	start := time.Unix(1000, 0)
	clk := &fakeClock{t: start}
	l := clientlimit.NewRateLimiter(1, 1, clk.now)
	l.Allow(bg, "a")
	assert.Equal(t, 1, l.Allow(bg, "a").Refused)
	clk.t = start.Add(59 * time.Second)
	l.Allow(bg, "a")
	assert.Zero(t, l.Allow(bg, "a").Refused)
	clk.t = start.Add(time.Minute)
	l.Allow(bg, "trigger sweep")
	assert.Equal(t, 2, l.Tracked())
	l.Allow(bg, "a")
	assert.Equal(t, 2, l.Allow(bg, "a").Refused)
}
