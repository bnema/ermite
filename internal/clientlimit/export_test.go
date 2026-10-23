// SPDX-License-Identifier: AGPL-3.0-or-later

package clientlimit

// MaxTracked is the bound on the addresses a Limiter remembers.
const MaxTracked = maxTracked

// Tracked returns how many clients have failures on record.
func (l *Limiter) Tracked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.failures)
}

// MaxBuckets is the bound on the clients a RateLimiter remembers.
const MaxBuckets = maxBuckets

// Tracked returns how many clients have a bucket.
func (l *RateLimiter) Tracked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// Tracked returns how many clients have submissions on record.
func (l *SubmissionLimiter) Tracked() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.subs)
}
