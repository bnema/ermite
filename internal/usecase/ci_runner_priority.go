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
		}
	}
}

func matchesRunner(job domain.CIJob, labels, kinds []string) bool {
	if job.Deps != nil {
		return wantsKind(kinds, "deps") && supportsDeps(kinds, job.Deps.Requires) && domain.LabelsMatch(job.Labels, labels)
	}
	return wantsKind(kinds, "workflow") && domain.LabelsMatch(job.Labels, labels)
}

func (c *CI) preferredRunnerOffers(ctx context.Context, runner domain.CIRunner, now time.Time) ([]runnerOffer, error) {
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
	var offers []domain.CIRunner
	c.mu.Lock()
	for _, r := range runners {
		if r.ID == runner.ID || r.Priority <= runner.Priority {
			continue
		}
		activity := c.runnerPolls[r.ID]
		if activity == nil || (activity.open == 0 && now.Sub(activity.ended) > c.cfg.RunnerPriorityWindow) {
			continue
		}
		r.Labels, r.Kinds = activity.offer.labels, activity.offer.kinds
		offers = append(offers, r)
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
	out := make([]runnerOffer, 0, len(offers))
	for _, r := range offers {
		if !busy[r.ID] {
			out = append(out, runnerOffer{r.Labels, r.Kinds})
		}
	}
	return out, nil
}

// waitForQueue owns the grace timer for this wait, so a queue wake or the
// end of a poll cancels it rather than leaving a delayed callback behind.
func (c *CI) waitForQueue(ctx context.Context, wake <-chan struct{}, deadline <-chan time.Time, retryAt time.Time) pollWake {
	var grace <-chan time.Time
	if !retryAt.IsZero() {
		timer := time.NewTimer(retryAt.Sub(c.now()))
		defer timer.Stop()
		grace = timer.C
	}
	select {
	case <-wake:
		return pollQueueChanged
	case <-grace:
		c.wakeQueue()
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
