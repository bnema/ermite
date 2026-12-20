// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// AutoMergeConfig holds dependencies of the asynchronous merge evaluator.
type AutoMergeConfig struct {
	MRs      *MergeRequests
	Store    ports.MergeRequestStore
	Meta     ports.RepoMetaStore
	Git      ports.MergeGit
	Checks   ports.CIChecksReader
	Activity ports.CIActivity
	Tokens   ports.TokenStore
	Clock    ports.Clock
	After    func(time.Duration) <-chan time.Time
}

// AutoMerge serializes evaluation within each repository. Triggers only enqueue
// work, including when invoked while CI or merge-request locks are held. Its
// work and retry state are keyed by repository ID: a repository deleted and
// created again under its name shares nothing with the old one.
type AutoMerge struct {
	cfg            AutoMergeConfig
	ctx            context.Context
	cancel         context.CancelFunc
	wg             sync.WaitGroup
	mu             sync.Mutex
	pending        map[domain.RepoID]bool
	dirty          map[domain.RepoID]bool
	order          []domain.RepoID
	running, again map[domain.RepoID]bool
	wake           chan struct{}
	retryMu        sync.Mutex
	retries        map[domain.RepoID]int
	scheduled      map[domain.RepoID]bool
	heap           []retryItem
	retryKick      chan struct{}
	closed         bool
}

var _ ports.AutoMergeTrigger = (*AutoMerge)(nil)

// NewAutoMerge builds an evaluator; call Start once, and Close before MRs.Wait.
func NewAutoMerge(ctx context.Context, cfg AutoMergeConfig) *AutoMerge {
	if cfg.After == nil {
		cfg.After = time.After
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &AutoMerge{cfg: cfg, ctx: ctx, cancel: cancel,
		pending: map[domain.RepoID]bool{}, dirty: map[domain.RepoID]bool{}, running: map[domain.RepoID]bool{}, again: map[domain.RepoID]bool{}, wake: make(chan struct{}, 1),
		retries: map[domain.RepoID]int{}, scheduled: map[domain.RepoID]bool{}, retryKick: make(chan struct{}, 1)}
}

// Start starts workers and discovers repositories, retrying failed discovery.
func (s *AutoMerge) Start() {
	s.wg.Add(2 + defaultMergeabilityWorkers)
	go s.scheduler()
	go func() {
		defer s.wg.Done()
		for attempt := 0; attempt <= mergeabilityRetries; attempt++ {
			repos, err := s.cfg.Store.ListOpenAll(s.ctx)
			if err == nil {
				// A repository that could not be read is tried again with
				// the whole list: marking an intent twice is harmless.
				err = s.discover(repos)
			}
			if err == nil {
				return
			}
			if s.ctx.Err() != nil {
				return
			}
			if attempt == mergeabilityRetries {
				ctxLog(s.ctx).Error().Err(err).Int("attempt", attempt+1).Msg("auto-merge: discover the repositories at startup; giving up")
				return
			}
			ctxLog(s.ctx).Warn().Err(err).Int("attempt", attempt+1).Msg("auto-merge: discover the repositories at startup; retrying")
			select {
			case <-s.ctx.Done():
				return
			case <-s.cfg.After(mergeBackoff(attempt + 1)):
			}
		}
	}()
	for range defaultMergeabilityWorkers {
		go s.loop()
	}
}

// discover marks the repositories of the open merge requests that hold an
// intent. ListOpenAll names them, so they are resolved to their IDs once each;
// one gone meanwhile has nothing to merge. It returns the failures to read
// the others, joined, so that the caller tries them again.
func (s *AutoMerge) discover(mrs []domain.MergeRequest) error {
	seen := map[domain.RepoName]bool{}
	var errs []error
	for _, mr := range mrs {
		if mr.AutoMerge == nil || seen[mr.Repo] {
			continue
		}
		seen[mr.Repo] = true
		repo, err := s.cfg.Meta.Get(s.ctx, mr.Repo)
		if errors.Is(err, domain.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("read repository %q: %w", mr.Repo, err))
			continue
		}
		s.OnAutoMergeEnabled(s.ctx, repo.ID)
	}
	return errors.Join(errs...)
}

// Close cancels workers and pending retry waits, then waits for them.
func (s *AutoMerge) Close(_ context.Context) {
	s.retryMu.Lock()
	s.closed = true
	s.retryMu.Unlock()
	s.cancel()
	s.wg.Wait()
}

func (s *AutoMerge) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *AutoMerge) markDirty(repo domain.RepoID) {
	s.mu.Lock()
	if !s.pending[repo] {
		s.mu.Unlock()
		return
	}
	if s.running[repo] {
		s.again[repo] = true
	} else if !s.dirty[repo] {
		s.dirty[repo] = true
		s.order = append(s.order, repo)
	}
	s.mu.Unlock()
	s.signal()
}

func (s *AutoMerge) next() (domain.RepoID, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.order) == 0 {
		return "", false
	}
	repo := s.order[0]
	s.order = s.order[1:]
	delete(s.dirty, repo)
	s.running[repo] = true
	if len(s.order) > 0 {
		s.signal()
	}
	return repo, true
}

func (s *AutoMerge) loop() {
	defer s.wg.Done()
	for s.ctx.Err() == nil {
		repo, found := s.next()
		if !found {
			select {
			case <-s.ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		if s.evaluate(repo) {
			s.retryDone(repo)
		} else {
			s.retry(repo)
		}
		s.mu.Lock()
		delete(s.running, repo)
		if s.again[repo] {
			delete(s.again, repo)
			s.dirty[repo] = true
			s.order = append(s.order, repo)
			s.signal()
		}
		s.mu.Unlock()
	}
}

// OnRepoChanged marks and wakes only; it never merges on the caller's stack.
func (s *AutoMerge) OnRepoChanged(_ context.Context, id domain.RepoID) { s.markDirty(id) }

// OnAutoMergeEnabled remembers an intent before queuing evaluation.
func (s *AutoMerge) OnAutoMergeEnabled(_ context.Context, repo domain.RepoID) {
	s.mu.Lock()
	s.pending[repo] = true
	if s.running[repo] {
		s.again[repo] = true
	}
	s.mu.Unlock()
	s.markDirty(repo)
}

func (s *AutoMerge) evaluate(repo domain.RepoID) bool {
	err := s.evaluateRepo(repo)
	if err != nil && s.ctx.Err() == nil {
		ctxLog(s.ctx).Error().Err(err).Str("repo_id", string(repo)).Msg("auto-merge: evaluate repository")
	}
	return err == nil || s.ctx.Err() != nil
}

// evaluateRepo evaluates the intents of the repository of ID repo. A
// repository gone (deleted, or replaced under its name) has nothing left to
// merge: its marks are dropped.
func (s *AutoMerge) evaluateRepo(repo domain.RepoID) error {
	ctx := s.ctx
	meta, err := s.cfg.Meta.GetByID(ctx, repo)
	if errors.Is(err, domain.ErrNotFound) {
		s.forget(repo)
		return nil
	}
	if err != nil {
		return err
	}
	mrs, err := s.cfg.Store.ListOpen(ctx, repo)
	if errors.Is(err, domain.ErrNotFound) {
		s.forget(repo)
		return nil
	}
	if err != nil {
		return err
	}
	hasIntent := slices.ContainsFunc(mrs, func(mr domain.MergeRequest) bool { return mr.AutoMerge != nil })
	if !hasIntent {
		s.mu.Lock()
		// An enable arriving during this scan requests another pass. Do not
		// erase its mark based on the older store snapshot.
		if !s.again[repo] {
			delete(s.pending, repo)
		}
		s.mu.Unlock()
	}
	var failures []error
	for _, mr := range mrs {
		if ctx.Err() != nil {
			return nil
		}
		if mr.AutoMerge == nil {
			continue
		}
		if err := s.evaluateMR(ctx, meta, mr); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *AutoMerge) evaluateMR(ctx context.Context, repo domain.Repo, mr domain.MergeRequest) error {
	intent := mr.AutoMerge
	settings := repo.EffectiveSettings()
	cancel := func(reason string) error { return s.cfg.MRs.cancelAuto(ctx, repo, mr, reason) }
	if !settings.AllowAutoMerge {
		return cancel("auto-merge was turned off in the repository settings")
	}
	if !settings.Allows(intent.Mode) {
		return cancel(fmt.Sprintf("the %s merge mode is no longer allowed", intent.Mode))
	}
	head, err := s.cfg.Git.BranchHead(ctx, repo.ID, mr.Source)
	if errors.Is(err, domain.ErrNotFound) || (err == nil && head.IsZero()) {
		return cancel("the source branch was deleted")
	}
	if err != nil {
		return err
	}
	if head != intent.HeadID {
		return cancel("the branch moved to " + head.String()[:7])
	}
	// An enabler that can no longer merge cancels at once, even while CI is
	// pending: the intent must not stay shown as enabled. This check only
	// cancels; the merge itself resolves the enabler again under the merge lock.
	if _, err := enablerCanMerge(ctx, s.cfg.Tokens, intent, mr, repo.ID, s.cfg.Clock.Now()); err != nil {
		if errors.Is(err, domain.ErrForbidden) {
			return cancel(autoMergeReason(err))
		}
		return err
	}
	if s.cfg.Activity != nil && !s.cfg.Activity.Settled(ctx, repo.ID, mr.Number) {
		return nil
	}
	checks, err := s.cfg.Checks.CommitChecks(ctx, repo.ID, head.String())
	if err != nil {
		return err
	}
	if !hasSuccessfulCheck(checks) {
		return nil
	}
	_, err = s.cfg.MRs.mergeAs(ctx, domain.Principal{}, mr.Repo, mr.Number, ports.MergeParams{Mode: intent.Mode, HeadID: intent.HeadID}, mergeOpts{auto: &autoMergeOpts{repoID: repo.ID, intent: intent, tokens: s.cfg.Tokens, activity: s.cfg.Activity}})
	switch {
	case err == nil, errors.Is(err, errAutoMergeWait):
		return nil
	case errors.Is(err, domain.ErrPreconditionFailed), errors.Is(err, domain.ErrForbidden), errors.Is(err, domain.ErrUnauthenticated):
		return cancel(autoMergeReason(err))
	default:
		return err
	}
}

// forget drops the pending intent mark of a repository that is gone, unless an
// enable arrived meanwhile (it asks for another pass, which finds it gone too).
func (s *AutoMerge) forget(repo domain.RepoID) {
	s.mu.Lock()
	if !s.again[repo] {
		delete(s.pending, repo)
	}
	s.mu.Unlock()
}

// Removing a known sentinel's presentation prefix is display formatting, not
// error classification (which always uses errors.Is).
func autoMergeReason(err error) string {
	text := err.Error()
	for _, sentinel := range []error{domain.ErrPreconditionFailed, domain.ErrForbidden, domain.ErrUnauthenticated} {
		text = strings.TrimPrefix(text, sentinel.Error()+": ")
	}
	return text
}

func (s *AutoMerge) retry(key domain.RepoID) {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	if s.closed || s.scheduled[key] {
		return
	}
	s.retries[key]++
	n := s.retries[key]
	if n > mergeabilityRetries {
		delete(s.retries, key)
		return
	}
	s.scheduled[key] = true
	it := retryItem{due: s.cfg.Clock.Now().Add(mergeBackoff(n)), key: key}
	i, _ := slices.BinarySearchFunc(s.heap, it, func(a, b retryItem) int {
		if a.due.After(b.due) {
			return 1
		}
		return -1 // equal dues keep their insertion order
	})
	s.heap = slices.Insert(s.heap, i, it)
	if i == 0 {
		select {
		case s.retryKick <- struct{}{}:
		default:
		}
	}
}

// scheduler is the only goroutine that waits for retries: it sleeps until the
// earliest is due and puts it back in the normal queue.
func (s *AutoMerge) scheduler() {
	defer s.wg.Done()
	// The timer armed for waited; a kick re-arms it only when the earliest
	// retry changed, so a stale kick never starts a second timer.
	var (
		after  <-chan time.Time
		waited retryItem
	)
	for {
		s.retryMu.Lock()
		var head retryItem
		has := len(s.heap) > 0
		if has {
			head = s.heap[0]
		}
		s.retryMu.Unlock()
		if !has {
			after = nil
			select {
			case <-s.ctx.Done():
				return
			case <-s.retryKick:
				continue
			}
		}
		if after == nil || head.key != waited.key || !head.due.Equal(waited.due) {
			after, waited = s.cfg.After(max(0, head.due.Sub(s.cfg.Clock.Now()))), head
		}
		select {
		case <-s.ctx.Done():
			return
		case <-s.retryKick:
			continue // an earlier retry may have arrived
		case <-after:
			after = nil
		}
		for _, k := range s.popDue(waited) {
			if s.ctx.Err() != nil {
				return
			}
			s.markDirty(k)
		}
	}
}

// popDue removes the waited item and the ones due as well. The waited item is
// removed regardless of the clock only when both its key and its deadline
// match: a replacement retry of the same repository is kept until it is due.
func (s *AutoMerge) popDue(waited retryItem) []domain.RepoID {
	s.retryMu.Lock()
	defer s.retryMu.Unlock()
	now := s.cfg.Clock.Now()
	var out []domain.RepoID
	s.heap = slices.DeleteFunc(s.heap, func(it retryItem) bool {
		if (it.key != waited.key || !it.due.Equal(waited.due)) && it.due.After(now) {
			return false
		}
		out = append(out, it.key)
		delete(s.scheduled, it.key)
		return true
	})
	return out
}

// retryDone forgets the failures of key after a success.
func (s *AutoMerge) retryDone(key domain.RepoID) {
	s.retryMu.Lock()
	delete(s.retries, key)
	delete(s.scheduled, key)
	s.heap = slices.DeleteFunc(s.heap, func(it retryItem) bool { return it.key == key })
	select {
	case s.retryKick <- struct{}{}:
	default:
	}
	s.retryMu.Unlock()
}

func enablerCanMerge(ctx context.Context, tokens ports.TokenStore, intent *domain.AutoMerge, mr domain.MergeRequest, id domain.RepoID, now time.Time) (domain.Principal, error) {
	fresh, valid, err := principalOfPusher(ctx, tokens, intent.EnabledBy, mr.Repo, now)
	if err != nil {
		return domain.Principal{}, err
	}
	if !valid || !fresh.Allows(domain.ScopeMRMerge, mr.Repo, id) || !fresh.AllowsRef("refs/heads/"+mr.Target) {
		return domain.Principal{}, fmt.Errorf("%w: the principal that enabled auto-merge can no longer merge %s", domain.ErrForbidden, mr.Target)
	}
	return fresh, nil
}
