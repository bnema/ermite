// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"fmt"
	"slices"
	"time"

	"bnema.dev/ermite/internal/domain"
)

type runnerOffer struct{ labels, kinds []string }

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

type assignmentPriority struct {
	c      *CI
	runner domain.CIRunner
	now    time.Time
	loaded bool
	offers []preferredOffer
	retry  priorityRetry
}

func (c *CI) assignmentPriority(runner domain.CIRunner) assignmentPriority {
	c.mu.Lock()
	defer c.mu.Unlock()
	return assignmentPriority{c: c, runner: runner, now: c.now(), retry: priorityRetry{revision: c.priorityRevision}}
}

func (p *assignmentPriority) skip(ctx context.Context, job domain.CIJob) (bool, error) {
	// Grace and the recent-poll window include their exact end time.
	grace := job.ReadyAt.Add(p.c.cfg.RunnerPriorityGrace).Add(time.Nanosecond)
	if !p.now.Before(grace) {
		return false, nil
	}
	if !p.loaded {
		p.loaded = true
		var err error
		p.offers, err = p.c.preferredRunnerOffers(ctx, p.runner, p.now)
		if err != nil {
			return false, err
		}
	}
	skip := false
	for _, offer := range p.offers {
		if !matchesRunner(job, offer.labels, offer.kinds) {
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
func (c *CI) beginRunnerPoll(id string, labels, kinds []string) func() {
	c.mu.Lock()
	activity := c.runnerPolls[id]
	if activity == nil {
		activity = &runnerPollActivity{}
		c.runnerPolls[id] = activity
	}
	if activity.open == 0 || !slices.Equal(activity.offer.labels, labels) || !slices.Equal(activity.offer.kinds, kinds) {
		c.priorityChangedLocked()
	}
	activity.offer = runnerOffer{slices.Clone(labels), slices.Clone(kinds)}
	activity.open++
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		// Do not resurrect a removed runner when its poll returns.
		if c.runnerPolls[id] == activity {
			activity.open--
			activity.ended = c.now()
			c.priorityChangedLocked()
		}
	}
}

func matchesRunner(job domain.CIJob, labels, kinds []string) bool {
	if job.Deps != nil {
		return wantsKind(kinds, "deps") && supportsDeps(kinds, job.Deps.Requires) && domain.LabelsMatch(job.Labels, labels)
	}
	return wantsKind(kinds, "workflow") && domain.LabelsMatch(job.Labels, labels)
}

func (c *CI) preferredRunnerOffers(ctx context.Context, runner domain.CIRunner, now time.Time) ([]preferredOffer, error) {
	runners, err := c.cfg.Store.ListRunners(ctx)
	if err != nil {
		return nil, fmt.Errorf("list runners for priority: %w", err)
	}
	// An open poll may predate a priority change.
	for _, r := range runners {
		if r.ID == runner.ID {
			runner.Priority = r.Priority
			break
		}
	}
	var offers []preferredOffer
	c.mu.Lock()
	for _, r := range runners {
		if r.ID == runner.ID || r.Priority <= runner.Priority {
			continue
		}
		activity := c.runnerPolls[r.ID]
		if activity == nil {
			continue
		}
		offer := preferredOffer{runnerOffer: activity.offer, id: r.ID}
		if activity.open == 0 {
			offer.expires = activity.ended.Add(c.cfg.RunnerPriorityWindow).Add(time.Nanosecond)
			if !now.Before(offer.expires) {
				continue
			}
		}
		offers = append(offers, offer)
	}
	c.mu.Unlock()
	if len(offers) == 0 {
		return nil, nil
	}

	// Capacity is not reported; for priority, only runners with no assigned
	// or running job count as having a free slot.
	active, err := c.cfg.Store.ListActiveJobs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active jobs for priority: %w", err)
	}
	busy := make(map[string]bool, len(active))
	for _, job := range active {
		busy[job.RunnerID] = true
	}
	out := offers[:0]
	for _, r := range offers {
		if !busy[r.id] {
			out = append(out, r)
		}
	}
	return out, nil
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
