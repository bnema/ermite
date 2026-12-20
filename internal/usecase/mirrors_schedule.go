// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/zerowrap"
)

// Start starts the bounded worker pool and UTC scheduler exactly once.
func (m *Mirrors) Start() {
	m.start.Do(func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.closed {
			return
		}
		m.wg.Add(m.cfg.Workers + 1)
		for i := 0; i < m.cfg.Workers; i++ {
			go func() {
				defer m.wg.Done()
				for {
					select {
					case <-m.ctx.Done():
						return
					case id := <-m.jobs:
						m.run(id)
					}
				}
			}()
		}
		go func() {
			defer m.wg.Done()
			ticker := time.NewTicker(m.cfg.ScheduleTick)
			defer ticker.Stop()
			for {
				select {
				case <-m.ctx.Done():
					return
				case <-ticker.C:
					m.ScheduleNow(m.ctx)
				}
			}
		}()
	})
}

// Close cancels workers and waits until they stop or the caller's deadline expires.
func (m *Mirrors) Close(ctx context.Context) {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.mu.Unlock()
	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

// OnPush marks the repository of ID id dirty without I/O or waiting for a
// worker. A repository created again under a name has another ID: the marks
// of the one deleted never make it look clean or dirty.
func (m *Mirrors) OnPush(_ context.Context, id domain.RepoID, _ []domain.RefUpdate) {
	if id == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		g := m.gens[id]
		g.dirty++
		m.gens[id] = g
	}
}

// ScheduleNow examines the current minute; missed minutes are not replayed. A repository that
// was due but found the queue full is kept and retried on the next calls, so a full queue
// delays a sync instead of skipping a period. Workers must be running (Start).
func (m *Mirrors) ScheduleNow(ctx context.Context) {
	m.scheduleMu.Lock()
	defer m.scheduleMu.Unlock()
	now := m.cfg.Clock.Now().UTC()
	minute := now.Truncate(time.Minute)
	newMinute := minute.After(m.lastMinute)
	if !newMinute && len(m.deferred) == 0 {
		return
	}
	log := zerowrap.FromCtx(ctx)
	repos, err := m.cfg.Meta.List(ctx)
	if err != nil {
		log.Warn().Err(err).Msg("mirror schedule: cannot list repositories")
		return
	}
	if newMinute {
		m.lastMinute = minute
	}
	live := make(map[domain.RepoID]bool, len(repos))
	for _, r := range repos {
		if ctx.Err() != nil {
			return
		}
		live[r.ID] = true
		_, wasDeferred := m.deferred[r.ID]
		if !newMinute && !wasDeferred {
			continue
		}
		delete(m.deferred, r.ID)
		t, err := m.target(ctx, r)
		if err != nil || !t.Enabled {
			continue
		}
		s, err := m.status(ctx, r)
		if err != nil || s.State == domain.MirrorPaused {
			continue
		}
		due := wasDeferred
		if !due {
			if s.State == domain.MirrorFailing {
				due = !now.Before(s.NextRetryAt)
			} else {
				due = (domain.CronSchedule{Cron: t.Cron, Loc: time.UTC}).Due(minute)
			}
		}
		if !due {
			continue
		}
		m.mu.Lock()
		g := m.gens[r.ID]
		m.mu.Unlock()
		if s.State == domain.MirrorOK && g.cleanKnown && g.clean == g.dirty {
			snapshot, e := m.cfg.Store.GetSnapshot(ctx, r.ID)
			if e == nil && snapshot.URL == t.URL && snapshot.AllBranches == t.AllBranches {
				continue
			}
		}
		if _, _, err := m.enqueue(r.ID, mirrorReq{}); errors.Is(err, domain.ErrResourceExhausted) {
			m.deferred[r.ID] = struct{}{}
			log.Warn().Str("repo", r.Name.String()).Msg("mirror queue full: sync deferred")
		}
	}
	for id := range m.deferred {
		if !live[id] {
			delete(m.deferred, id)
		}
	}
	m.mu.Lock()
	for id := range m.gens {
		if !live[id] {
			delete(m.gens, id)
		}
	}
	m.mu.Unlock()
}
