// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"bnema.dev/ermite/internal/domain"
)

type runnerOffer struct {
	labels, kinds []string
	capacity      int // jobs the runner can run at once, at least 1
}

type preferredOffer struct {
	runnerOffer
	id      string
	expires time.Time // zero while at least one poll is open
}

type priorityRetry struct {
	at       time.Time
	revision uint64
}

// priorityChangedLocked invalidates a snapshot even if a deferred poll has not
// reached its wait yet. Only registered priority waiters receive a broadcast.
func (c *CI) priorityChangedLocked() {
	c.priorityRevision++
	if c.priorityWaiters > 0 && c.priorityWake != nil {
		close(c.priorityWake)
		c.priorityWake = nil
	}
}

// loadRunnerPriorities seeds the index before the workers start; until it
// succeeds, the watchdog calls it again on each tick. Runner mutations and
// assignments share c.assign so the store and index stay ordered.
func (c *CI) loadRunnerPriorities() {
	c.assign.Lock()
	defer c.assign.Unlock()
	c.mu.Lock()
	loaded := c.prioritiesLoaded
	c.mu.Unlock()
	if loaded {
		return
	}
	runners, err := c.cfg.Store.ListRunners(c.ctx)
	if err != nil {
		ctxLog(c.ctx).Error().Err(err).Msg("ci: load runner priorities")
		return
	}
	priorities := make(map[string]int)
	for _, r := range runners {
		if r.Priority != 0 {
			priorities[r.ID] = r.Priority
		}
	}
	c.mu.Lock()
	c.runnerPriorities = priorities
	c.prioritiesLoaded = true
	c.priorityChangedLocked()
	c.mu.Unlock()
}

// pollMattersLocked reports whether a poll of the runner can change what a
// deferred waiter sees: only a runner ranked above the lowest priority in use
// (unindexed runners count as zero) can be preferred over someone. A runner
// whose priority rises later bumps the revision in SetRunnerPriority.
func (c *CI) pollMattersLocked(id string) bool {
	if len(c.runnerPriorities) == 0 {
		return false
	}
	lowest := 0
	for _, p := range c.runnerPriorities {
		lowest = min(lowest, p)
	}
	return c.runnerPriorities[id] > lowest
}

// SetRunnerPriority persists a scheduling preference, updates the index and
// returns the runner as stored. UpdateRunner calls it; nothing else writes the
// priority to the store.
func (c *CI) SetRunnerPriority(ctx context.Context, principal domain.Principal, id string, priority int) (domain.CIRunner, error) {
	if err := canManageRunners(principal); err != nil {
		return domain.CIRunner{}, err
	}
	c.assign.Lock()
	defer c.assign.Unlock()
	r, err := c.cfg.Store.SetRunnerPriority(ctx, id, priority)
	if err != nil {
		return domain.CIRunner{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runnerPriorities[id] == priority {
		return r, nil
	}
	if priority == 0 {
		delete(c.runnerPriorities, id)
	} else {
		if c.runnerPriorities == nil {
			c.runnerPriorities = make(map[string]int)
		}
		c.runnerPriorities[id] = priority
	}
	c.priorityChangedLocked()
	return r, nil
}

type assignmentPriority struct {
	c        *CI
	runnerID string
	now      time.Time
	loaded   bool
	offers   []preferredOffer
	active   map[string]int // jobs per runner; nil until the first matching higher-priority offer
	retry    priorityRetry
}

func (c *CI) assignmentPriority(runner domain.CIRunner) assignmentPriority {
	return assignmentPriority{c: c, runnerID: runner.ID, now: c.now()}
}

func (p *assignmentPriority) skip(ctx context.Context, job domain.CIJob) (bool, error) {
	// Grace and the recent-poll window include their exact end time.
	grace := job.ReadyAt.Add(p.c.cfg.RunnerPriorityGrace).Add(time.Nanosecond)
	if !p.now.Before(grace) {
		return false, nil
	}
	if !p.loaded {
		p.loaded = true
		p.offers, p.retry.revision = p.c.preferredRunnerOffers(p.runnerID, p.now)
	}
	skip := false
	for _, offer := range p.offers {
		if !matchesRunner(job, offer.labels, offer.kinds) {
			continue
		}
		if p.active == nil {
			active, err := p.c.cfg.Store.ListActiveJobs(ctx)
			if err != nil {
				return false, fmt.Errorf("list active jobs for priority: %w", err)
			}
			p.active = make(map[string]int, len(active))
			for _, job := range active {
				p.active[job.RunnerID]++ // assigned and running
			}
		}
		if p.active[offer.id] >= offer.capacity {
			continue
		}
		skip = true
		next := grace
		if !offer.expires.IsZero() && offer.expires.Before(next) {
			next = offer.expires
		}
		if p.retry.at.IsZero() || next.Before(p.retry.at) {
			p.retry.at = next
		}
	}
	return skip, nil
}

type runnerPollActivity struct {
	offer runnerOffer // most recently started poll, even if it ended
	open  int
	ended time.Time // latest poll completion
}

// beginRunnerPoll tracks FetchJob independently of job heartbeats and retried
// assignments. Overlapping polls keep the runner recent until all of them end.
func (c *CI) beginRunnerPoll(id string, labels, kinds []string, capacity int) *runnerPollActivity {
	capacity = max(capacity, 1) // older runners report none
	c.mu.Lock()
	defer c.mu.Unlock()
	activity := c.runnerPolls[id]
	if activity == nil {
		activity = &runnerPollActivity{}
		c.runnerPolls[id] = activity
	}
	changed := activity.open == 0 || !slices.Equal(activity.offer.labels, labels) || !slices.Equal(activity.offer.kinds, kinds) || activity.offer.capacity != capacity
	if changed && c.pollMattersLocked(id) {
		c.priorityChangedLocked()
	}
	activity.offer = runnerOffer{labels: slices.Clone(labels), kinds: slices.Clone(kinds), capacity: capacity}
	activity.open++
	return activity
}

func (c *CI) endRunnerPoll(id string, activity *runnerPollActivity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Do not resurrect a removed runner when its poll returns.
	if c.runnerPolls[id] == activity {
		activity.open--
		activity.ended = c.now()
		// While another poll is open the offer stays without expiry: nothing a
		// waiter computed changes until the last one ends.
		if activity.open == 0 && c.pollMattersLocked(id) {
			c.priorityChangedLocked()
		}
	}
}

func (c *CI) dropRunnerPoll(id string, activity *runnerPollActivity) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runnerPolls[id] == activity {
		delete(c.runnerPolls, id)
		c.priorityChangedLocked()
	}
}

func (c *CI) pruneRunnerPolls(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	maps.DeleteFunc(c.runnerPolls, func(_ string, activity *runnerPollActivity) bool {
		return activity.open == 0 && now.Sub(activity.ended) > c.cfg.RunnerPriorityWindow
	})
}

func matchesRunner(job domain.CIJob, labels, kinds []string) bool {
	if job.Deps != nil {
		return wantsKind(kinds, "deps") && (job.Deps.Generate == nil || wantsKind(kinds, "deps.generate")) && supportsDeps(kinds, job.Deps.Requires) && domain.LabelsMatch(job.Labels, labels)
	}
	return wantsKind(kinds, "workflow") && domain.LabelsMatch(job.Labels, labels)
}

func (c *CI) preferredRunnerOffers(id string, now time.Time) ([]preferredOffer, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.runnerPriorities) == 0 {
		return nil, c.priorityRevision
	}
	priority := c.runnerPriorities[id]
	var offers []preferredOffer
	for other, activity := range c.runnerPolls {
		if c.runnerPriorities[other] <= priority {
			continue
		}
		offer := preferredOffer{runnerOffer: activity.offer, id: other}
		if activity.open == 0 {
			offer.expires = activity.ended.Add(c.cfg.RunnerPriorityWindow).Add(time.Nanosecond)
			if !now.Before(offer.expires) {
				continue
			}
		}
		offers = append(offers, offer)
	}
	return offers, c.priorityRevision
}

// waitForQueue owns the retry timer for this poll only.
func (c *CI) waitForQueue(ctx context.Context, wake <-chan struct{}, deadline <-chan time.Time, retry priorityRetry) pollWake {
	var expiry <-chan time.Time
	var changed <-chan struct{}
	if !retry.at.IsZero() {
		c.mu.Lock()
		if c.priorityRevision != retry.revision {
			c.mu.Unlock()
			// Make the retry immediately ready without bypassing the poll deadline.
			retry.at = time.Time{}
		} else {
			if c.priorityWake == nil {
				c.priorityWake = make(chan struct{})
			}
			changed = c.priorityWake
			c.priorityWaiters++
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				c.priorityWaiters--
				c.mu.Unlock()
			}()
		}
		delay := time.Duration(0)
		if !retry.at.IsZero() {
			delay = retry.at.Sub(c.now())
		}
		timer := time.NewTimer(delay)
		defer timer.Stop()
		expiry = timer.C
	}
	select {
	case <-wake:
		return pollQueueChanged
	case <-changed:
		return pollQueueChanged
	case <-expiry:
		return pollQueueChanged
	case <-deadline:
		return pollTimedOut
	case <-ctx.Done():
		return pollCanceled
	case <-c.ctx.Done():
		return pollShutdown
	}
}

type pollWake uint8

const (
	pollQueueChanged pollWake = iota
	pollTimedOut
	pollCanceled
	pollShutdown
)
