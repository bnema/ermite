// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"golang.org/x/mod/semver"
)

const (
	// maxDepsManifestBytes bounds a manifest Bernard reads.
	maxDepsManifestBytes = 1 << 20
	// depsCheckTimeout bounds a synchronous check of one repository and the
	// check of a runner report when its job completes.
	depsCheckTimeout = 60 * time.Second
	// depsBackgroundCheckTimeout bounds a check nobody waits for: the daily
	// one and the one after a merge. npm lookups take at most three minutes
	// of it (deps.NPM), the rest is for Go, Actions and the store.
	depsBackgroundCheckTimeout = 5 * time.Minute
	// defaultBernardTick is how often the daily schedule looks at the clock.
	defaultBernardTick = time.Minute
)

// BernardConfig configures Bernard.
type BernardConfig struct {
	// Jobs lists CI jobs waiting for a runner.
	Jobs ports.CIReadyJobLister
	// Logs optionally provides job log tails.
	Logs ports.CILogStore
	// Concurrency is the dependency run limit.
	Concurrency int
	// AutoOpen enables automatic patch/minor merge requests.
	AutoOpen   bool
	Store      ports.DepsStore
	Meta       ports.RepoMetaStore
	Reader     ports.RepoReader
	Ecosystems []ports.DepsEcosystem
	// Registry returns a fresh registry, with its own cache, for each run.
	Registry func() ports.DepsRegistry
	Bus      ports.EventBus
	Clock    ports.Clock
	// CheckAt is the cron expression (UTC) of the daily check.
	CheckAt string
	// AutoOpenAt is the five-field UTC cron of the windows in which Bernard queues its automatic merge requests.
	AutoOpenAt string
	// Cooldown is how old a version must be to be proposed.
	Cooldown time.Duration
	// Snooze is how long a snooze hides a repository.
	Snooze time.Duration
	// JobTimeout is the time budget of a dependency job once a runner has it
	// (rounded up to the minute); ten minutes when zero. The wait for a runner
	// is CI's queue timeout.
	JobTimeout time.Duration
	// Runs starts and cancels the CI runs of the dependency jobs; may be nil
	// in a Bernard that does not open merge requests.
	Runs ports.DepsRunner
	// Runners lists registered runner capabilities for Open; required with Runs.
	Runners ports.RunnerLister
	// RunnerLabel is the runner label that serves the dependency jobs.
	RunnerLabel string
	// Tick is how often the schedule looks at the clock; one minute when zero.
	Tick time.Duration

	// The ports below are for Open and may be nil in a Bernard that only checks.

	// Repos gives the default branch.
	Repos ports.GitRepos
	// Git reads the branches and writes the tree, the commit and the branch.
	Git ports.MergeGit
	// Signer signs Bernard's commits with the instance key.
	Signer ports.CommitSigner
	// Committer is the instance identity.
	Committer domain.Identity
	// Tips records who pushes bernard/deps; may be nil.
	Tips ports.CIRefTipStore
	// CI starts the runs of a push; may be nil.
	CI ports.WorkflowTrigger
	// MRs opens the merge request as Bernard.
	MRs ports.MergeRequestService
	// MRStore tells whether the stored merge request is still open.
	MRStore ports.MergeRequestStore
	// Hold starts the runs CI held on a draft head that became final without
	// a new commit; may be nil.
	Hold interface {
		ReleaseHold(ctx context.Context, repo domain.RepoName, id domain.RepoID, branch string, sha domain.ObjectID, created bool) error
	}
}

// Bernard checks the dependencies of the repositories every day and keeps the
// pending updates. It implements ports.DepsService.
type Bernard struct {
	cfg      BernardConfig
	cron     domain.CronSchedule
	autoCron domain.Cron
	ctx      context.Context
	stop     context.CancelFunc
	wg       sync.WaitGroup
	start    sync.Once

	mu     sync.Mutex
	closed bool

	runMu sync.Mutex // serialises ScheduleNow
	last  time.Time  // last minute looked at

	lockMu sync.Mutex
	locks  map[domain.RepoID]*sync.Mutex // one lock per repository (by ID), for Open and the merge request events

	wake    chan struct{} // wakes the queue (bernard_queue.go)
	drainMu sync.Mutex    // one drain of the queue at a time
	stepErr error         // the error of the last queue step, under drainMu
}

var _ ports.DepsService = (*Bernard)(nil)

// NewBernard builds Bernard. It returns domain.ErrInvalid for a missing port or
// a bad cron expression.
func NewBernard(cfg BernardConfig) (*Bernard, error) {
	if cfg.Store == nil || cfg.Meta == nil || cfg.Reader == nil || cfg.Registry == nil || cfg.Bus == nil || cfg.Clock == nil {
		return nil, fmt.Errorf("%w: bernard needs a store, meta, reader, registry, bus and clock", domain.ErrInvalid)
	}
	cfg.RunnerLabel = strings.TrimSpace(cfg.RunnerLabel)
	if cfg.Runs != nil && cfg.RunnerLabel == "" {
		return nil, fmt.Errorf("%w: bernard needs a runner label for its dependency jobs", domain.ErrInvalid)
	}
	if cfg.Runs != nil && cfg.Runners == nil {
		return nil, fmt.Errorf("%w: bernard needs the runner list for its dependency jobs", domain.ErrInvalid)
	}
	cron, err := domain.ParseCron(cfg.CheckAt)
	if err != nil {
		return nil, fmt.Errorf("bernard check schedule: %w", err)
	}
	if cfg.AutoOpenAt == "" {
		cfg.AutoOpenAt = "* * * * *"
	}
	autoCron, err := domain.ParseCron(cfg.AutoOpenAt)
	if err != nil {
		return nil, fmt.Errorf("bernard automatic opening schedule: %w", err)
	}
	if cfg.Tick <= 0 {
		cfg.Tick = defaultBernardTick
	}
	if cfg.JobTimeout <= 0 {
		cfg.JobTimeout = defaultDepsJobTimeout
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}
	ctx, stop := context.WithCancel(context.Background())
	return &Bernard{cfg: cfg, autoCron: autoCron, cron: domain.CronSchedule{Cron: cron, Loc: time.UTC}, ctx: ctx, stop: stop, wake: make(chan struct{}, 1)}, nil
}

// Start starts the daily schedule, once.
func (b *Bernard) Start() {
	b.start.Do(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.closed {
			return
		}
		sub := b.cfg.Bus.Subscribe(b.ctx) // before returning: no event is missed
		b.reconcileRuns(b.ctx, 0)         // the runs are the truth: settle the records left applying
		b.settleAllPending(b.ctx)         // the branches are the truth: settle the heads left pending
		b.wg.Add(3)
		go b.loop()
		go b.watchMergeRequests(sub)
		go b.queueLoop() // drains what a previous process left queued
	})
}

// Close stops the schedule and waits for it until ctx ends.
func (b *Bernard) Close(ctx context.Context) {
	b.mu.Lock()
	b.closed = true
	b.stop()
	b.mu.Unlock()
	done := make(chan struct{})
	go func() { b.wg.Wait(); close(done) }()
	select {
	case <-ctx.Done():
	case <-done:
	}
}

func (b *Bernard) loop() {
	defer b.wg.Done()
	t := time.NewTicker(b.cfg.Tick)
	defer t.Stop()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-t.C:
		}
		b.ScheduleNow(b.ctx)
	}
}

// ScheduleNow looks at the clock once: when a new minute is due by the cron
// expression it checks every repository, one after the other, with one
// registry. A panic is logged, not propagated. It is for the schedule and
// tests.
func (b *Bernard) ScheduleNow(ctx context.Context) {
	log := ctxLog(ctx)
	defer logPanic(zerowrap.FromCtx(ctx), "bernard scheduler panicked")
	b.runMu.Lock()
	defer b.runMu.Unlock()
	minute := b.cfg.Clock.Now().UTC().Truncate(time.Minute)
	if !minute.After(b.last) {
		return
	}
	b.last = minute
	if !b.cron.Due(minute) {
		return
	}
	b.reconcileRuns(ctx, depsReconcileGrace) // a run that ended unseen would keep its record applying for ever
	repos, err := b.cfg.Meta.List(ctx)
	if err != nil {
		log.Error().Err(err).Msg("bernard: list the repositories")
		return
	}
	reg := b.cfg.Registry()
	for _, r := range repos {
		if ctx.Err() != nil {
			return
		}
		if r.Archived {
			continue
		}
		rctx, cancel := context.WithTimeout(ctx, depsBackgroundCheckTimeout)
		_, err := b.checkID(rctx, reg, r.ID)
		cancel()
		if ctx.Err() == nil {
			logBackgroundCheck(ctx, r.Name, err, "bernard check failed")
		}
	}
}

// repoGoneError marks the domain.ErrNotFound of a check whose repository is
// gone: missing when the check starts, or when its result is stored. It still
// unwraps to domain.ErrNotFound, for the callers of Check.
type repoGoneError struct{ err error }

func (e repoGoneError) Error() string { return e.err.Error() }
func (e repoGoneError) Unwrap() error { return e.err }

// repoGone marks err as a gone repository when it is domain.ErrNotFound.
func repoGone(err error) error {
	if errors.Is(err, domain.ErrNotFound) {
		return repoGoneError{err}
	}
	return err
}

// logBackgroundCheck logs the error of a background check (the schedule, the
// check after a merge). A repository deleted while it was checked, which its
// lookup or its last write reports (repoGoneError), cancels the check: that
// is expected, logged at info; any other error, including a domain.ErrNotFound
// raised elsewhere, is logged as one.
func logBackgroundCheck(ctx context.Context, repo domain.RepoName, err error, msg string) {
	switch {
	case err == nil:
	case errors.As(err, new(repoGoneError)):
		ctxLog(ctx).Info().Str("repo", repo.String()).Msg("bernard: repository deleted during its check, check dropped")
	default:
		ctxLog(ctx).Error().Err(err).Str("repo", repo.String()).Msg(msg)
	}
}

// check looks for updates in the repository named name and stores them
// (checkRepo).
func (b *Bernard) check(ctx context.Context, reg ports.DepsRegistry, name domain.RepoName) (domain.RepoDeps, error) {
	repo, err := lookupRepo(ctx, b.cfg.Meta, name)
	if err != nil {
		return domain.RepoDeps{}, repoGone(err)
	}
	return b.checkRepo(ctx, reg, repo)
}

// checkID is check for the repository of ID id: one created again under its
// name is not checked.
func (b *Bernard) checkID(ctx context.Context, reg ports.DepsRegistry, id domain.RepoID) (domain.RepoDeps, error) {
	repo, err := b.cfg.Meta.GetByID(ctx, id)
	if err != nil {
		return domain.RepoDeps{}, repoGone(err)
	}
	return b.checkRepo(ctx, reg, repo)
}

// checkRepo looks for updates in repo and stores them, pinned to its ID. An
// archived repository is skipped and its stored record returned.
func (b *Bernard) checkRepo(ctx context.Context, reg ports.DepsRegistry, repo domain.Repo) (domain.RepoDeps, error) {
	name := repo.Name
	if repo.Archived {
		return b.cfg.Store.Get(ctx, repo.ID)
	}
	ups, skipped, err := b.detect(ctx, reg, name, repo.ID)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	slices.SortFunc(ups, func(a, c domain.DepUpdate) int {
		return cmpStrings(string(a.Ecosystem), string(c.Ecosystem), a.Directory, c.Directory, a.Name, c.Name)
	})
	// The result is installed under the repository lock, with the ignores as
	// they are now: an Ignore that ran during the detection is not undone.
	defer b.repoLock(repo.ID)()
	kept := ups[:0:0]
	for _, u := range ups {
		ignored, err := b.cfg.Store.IsIgnored(ctx, repo.ID, u.DepRef)
		if err != nil {
			return domain.RepoDeps{}, fmt.Errorf("ignored %s@%s: %w", u.Name, u.Version, err)
		}
		if !ignored {
			kept = append(kept, u)
		}
	}
	ups = kept
	allowed, err := b.allowedCarries(ctx, reg, name, repo.ID, ups, skipped)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	now := b.cfg.Clock.Now()
	fresh := 0
	moved, queued := false, false
	rec, err := b.cfg.Store.MutateForRepo(ctx, name, repo.ID, func(d *domain.RepoDeps) (bool, error) {
		fresh, moved = rebatch(d, carrySkipped(d, ups, skipped, allowed))
		d.Repo = name
		d.CheckedAt = now
		if b.autoWindowDue(*d, now) {
			d.AutoOpenWindowAt = now
			queued = b.autoEnqueue(d, now) // a queue hook (bernard_settings.go)
		}
		return true, nil
	})
	if err != nil {
		return domain.RepoDeps{}, repoGone(fmt.Errorf("store the updates: %w", err))
	}
	if fresh > 0 {
		b.cfg.Bus.Publish(ctx, domain.DependencyUpdatesFound{Repo: name, RepoID: repo.ID, Count: fresh, At: now})
	}
	if moved || queued {
		b.changed(ctx, name, repo.ID)
	}
	if queued {
		b.wakeQueue()
	}
	return rec, nil
}

// rebatch distributes ups into the base batch and the family batches of
// d (honouring d.SplitOut). A batch whose key still exists keeps its run and
// merge request state; one that disappears is kept, emptied, while it has a
// merge request or an applying run. It returns the number of new versions and
// whether the batches changed.
func rebatch(d *domain.RepoDeps, ups []domain.DepUpdate) (fresh int, moved bool) {
	base, majors := domain.SplitBatches(ups, d.SplitOut)
	next := append([]domain.DepBatch{{Updates: base}}, majors...)
	for i := range next {
		batch := &next[i]
		old, _, exists := d.Batch(batch.Key)
		if !domain.SameRefs(old.Refs(), batch.Refs()) {
			moved = true
		}
		updates := batch.Updates
		if exists {
			*batch = old
		}
		batch.Updates = slices.Clone(updates)
		for j := range batch.Updates {
			batch.Updates[j].New = !slices.Contains(old.Refs(), batch.Updates[j].DepRef)
			if batch.Updates[j].New {
				fresh++
			}
		}
		// Same versions from another current version (an overlapping
		// batch merged) change what the owner sees, and maybe Outdated.
		if !sameCurrents(old.Updates, batch.Updates) || old.Outdated() != batch.Outdated() {
			moved = true
		}
	}
	for _, old := range d.Batches {
		if slices.ContainsFunc(next, func(batch domain.DepBatch) bool { return batch.Key == old.Key }) {
			continue
		}
		if old.MR != 0 || old.State == domain.DepsApplying {
			// Kept for its merge request or run: a change only when it
			// loses its updates.
			moved = moved || len(old.Updates) != 0
			old.Updates = nil
			next = append(next, old)
		} else {
			moved = true // dropped
		}
	}
	slices.SortFunc(next[1:], func(a, b domain.DepBatch) int { return strings.Compare(string(a.Key), string(b.Key)) })
	d.Batches = next
	return fresh, moved
}

// depKey identifies a dependency, whatever its versions.
type depKey struct {
	eco       domain.DepsEcosystem
	dir, name string
}

func keyOf(u domain.DepUpdate) depKey { return depKey{u.Ecosystem, u.Directory, u.Name} }

// skipLane is one lane (same major or new major) of a dependency.
type skipLane struct {
	key   depKey
	major bool
}

func laneOf(u domain.DepUpdate) skipLane {
	return skipLane{keyOf(u), semver.Major(u.Version) != semver.Major(u.Current)}
}

// laneSkip records why a lane was not looked up this time. current is the
// manifest's version; recheck is true when nothing was known about the lane
// (a registry failure, a spent budget), so its stored update must pass the
// malicious-version check again before it is kept.
type laneSkip struct {
	current string
	recheck bool
}

// carryRef identifies a stored update a check may carry over.
type carryRef struct {
	domain.DepRef
	current string
}

// carriable lists the stored updates of skipped lanes the check found nothing
// for, still from the manifest's current version, one per lane.
func carriable(d domain.RepoDeps, ups []domain.DepUpdate, skipped map[skipLane]laneSkip) []domain.DepUpdate {
	if len(skipped) == 0 {
		return nil
	}
	found := map[skipLane]bool{}
	for _, u := range ups {
		found[laneOf(u)] = true
	}
	var out []domain.DepUpdate
	for _, batch := range d.Batches {
		for _, u := range batch.Updates {
			l := laneOf(u)
			if sk, ok := skipped[l]; ok && sk.current == u.Current && !found[l] {
				found[l] = true
				out = append(out, u)
			}
		}
	}
	return out
}

// allowedCarries decides, before the store mutation, which stored updates of
// skipped lanes may be kept: not ignored, and for lanes nothing was known
// about, not malicious. A failed advisory lookup drops the update (fail
// closed). It reads the record under the repository lock the caller holds.
func (b *Bernard) allowedCarries(ctx context.Context, reg ports.DepsRegistry, name domain.RepoName, id domain.RepoID, ups []domain.DepUpdate, skipped map[skipLane]laneSkip) (map[carryRef]bool, error) {
	if len(skipped) == 0 {
		return nil, nil
	}
	d, err := b.cfg.Store.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the dependency record: %w", err)
	}
	allowed := map[carryRef]bool{}
	for _, u := range carriable(d, ups, skipped) {
		ignored, err := b.cfg.Store.IsIgnored(ctx, id, u.DepRef)
		if err != nil {
			return nil, fmt.Errorf("ignored %s@%s: %w", u.Name, u.Version, err)
		}
		if ignored {
			continue
		}
		if skipped[laneOf(u)].recheck {
			mal, err := reg.Malicious(ctx, u.Ecosystem, versionName(u.Name, u.NewName), u.Version)
			if err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				ctxLog(ctx).Warn().Err(err).Str("repo", name.String()).Str("name", u.Name).Str("version", u.Version).Msg("bernard: advisory lookup failed, kept update dropped")
				continue
			}
			if mal {
				continue
			}
		}
		allowed[carryRef{u.DepRef, u.Current}] = true
	}
	return allowed, nil
}

// carrySkipped adds to ups the stored updates of skipped lanes the check
// found nothing for, so a registry failure keeps them, in their batch and not
// new, instead of dropping them until the next check proposes them again.
// Only updates allowedCarries accepted are kept: Mutate may run fn again on a
// newer record, and fn does no lookups.
func carrySkipped(d *domain.RepoDeps, ups []domain.DepUpdate, skipped map[skipLane]laneSkip, allowed map[carryRef]bool) []domain.DepUpdate {
	out := slices.Clone(ups)
	for _, u := range carriable(*d, ups, skipped) {
		if allowed[carryRef{u.DepRef, u.Current}] {
			out = append(out, u)
		}
	}
	return out
}

// changed tells the owner's live view that the record of the repository of ID
// id, named name, changed. It is called after the store mutation, never inside
// it.
func (b *Bernard) changed(ctx context.Context, name domain.RepoName, id domain.RepoID) {
	b.cfg.Bus.Publish(context.WithoutCancel(ctx), domain.DependencyUpdatesChanged{Repo: name, RepoID: id, At: b.cfg.Clock.Now()})
}

// sameCurrents reports whether every version in both lists updates from the
// same current version.
func sameCurrents(a, b []domain.DepUpdate) bool {
	current := make(map[domain.DepRef]string, len(a))
	for _, u := range a {
		current[u.DepRef] = u.Current
	}
	for _, u := range b {
		if c, ok := current[u.DepRef]; ok && c != u.Current {
			return false
		}
	}
	return true
}

func cmpStrings(pairs ...string) int {
	for i := 0; i+1 < len(pairs); i += 2 {
		if c := strings.Compare(pairs[i], pairs[i+1]); c != 0 {
			return c
		}
	}
	return 0
}

// detect returns the updates to propose at the tip of the default branch and
// the dependencies it could not look up this time.
func (b *Bernard) detect(ctx context.Context, reg ports.DepsRegistry, name domain.RepoName, id domain.RepoID) ([]domain.DepUpdate, map[skipLane]laneSkip, error) {
	res, err := b.cfg.Reader.ResolveRevision(ctx, id, domain.Revision{})
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil, nil // no repository directory, no default branch: nothing to check
	}
	if err != nil {
		return nil, nil, fmt.Errorf("resolve the default branch: %w", err)
	}
	rev := domain.RevisionOf(res.CommitID)
	paths, err := b.cfg.Reader.ListPaths(ctx, id, rev, domain.MaxPathEntries, domain.MaxPathBytes)
	if errors.Is(err, domain.ErrNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("list the paths: %w", err)
	}
	now := b.cfg.Clock.Now()
	skipped := map[skipLane]laneSkip{}
	var out []domain.DepUpdate
	for _, eco := range b.cfg.Ecosystems {
		files, err := b.readManifests(ctx, name, id, rev, eco.Manifests(paths))
		if err != nil {
			return nil, nil, err
		}
		if len(files) == 0 {
			continue
		}
		cands, skips, err := eco.Detect(ctx, files, reg)
		for _, sk := range skips {
			// Nothing is known about either lane of a dependency not looked up.
			key := depKey{eco.Name(), sk.Directory, sk.Name}
			for _, major := range []bool{false, true} {
				skipped[skipLane{key, major}] = laneSkip{current: sk.Current, recheck: true}
			}
		}
		if err != nil {
			return nil, nil, fmt.Errorf("detect %s dependencies: %w", eco.Name(), err)
		}
		for _, c := range cands {
			ups, err := b.candidateUpdates(ctx, reg, name, id, c, now, skipped)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, ups...)
		}
	}
	return out, skipped, nil
}

// readManifests reads the manifests of one ecosystem at rev; a manifest gone
// since the listing is left out, one larger than 1 MiB skipped with a warning.
func (b *Bernard) readManifests(ctx context.Context, name domain.RepoName, id domain.RepoID, rev domain.Revision, ins []ports.DepsInput) (map[domain.TreePath][]byte, error) {
	files := map[domain.TreePath][]byte{}
	for _, in := range ins {
		in.Optional = true // the listing and the read are not atomic
		more, _, err := b.readInputs(ctx, id, rev, []ports.DepsInput{in}, nil)
		if errors.Is(err, errDepsOversize) {
			ctxLog(ctx).Warn().Str("repo", name.String()).Str("path", in.Path.String()).Msg("bernard: manifest larger than 1 MiB skipped")
			continue
		}
		if err != nil {
			return nil, err
		}
		maps.Copy(files, more)
	}
	return files, nil
}

// candidateUpdates returns the updates of c to propose in the repository of ID
// id, at most one per lane (same major, cross major), and records in skipped a
// lane whose advisory lookup failed.
func (b *Bernard) candidateUpdates(ctx context.Context, reg ports.DepsRegistry, name domain.RepoName, id domain.RepoID, c domain.DepCandidate, now time.Time, skipped map[skipLane]laneSkip) ([]domain.DepUpdate, error) {
	var cbErr error // first error of the PickUpdates callbacks
	firstSeen := func(v domain.DepVersion) time.Time {
		at, err := b.cfg.Store.FirstSeen(ctx, c.Ecosystem, versionName(c.Name, v.Path), v.Version, v.SHA, now)
		if err != nil {
			if cbErr == nil {
				cbErr = fmt.Errorf("first seen of %s@%s: %w", c.Name, v.Version, err)
			}
			return time.Time{}
		}
		return at
	}
	ignored := func(ref domain.DepRef) bool {
		ok, err := b.cfg.Store.IsIgnored(ctx, id, ref)
		if err != nil {
			if cbErr == nil {
				cbErr = fmt.Errorf("ignored %s@%s: %w", ref.Name, ref.Version, err)
			}
			return true
		}
		return ok
	}
	ups := domain.PickUpdates(c, now, b.cfg.Cooldown, firstSeen, ignored)
	if cbErr != nil {
		return nil, cbErr
	}
	var out []domain.DepUpdate
	// Fit same-major and cross-major candidates independently, preserving
	// fallback to an older fitting version in each lane.
	for _, major := range []bool{false, true} {
		lane := slices.DeleteFunc(slices.Clone(ups), func(u domain.DepUpdate) bool { return (semver.Major(u.Version) != semver.Major(u.Current)) != major })
		up, ok, err := fittingUpdate(ctx, reg, name, c, lane)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		mal, err := reg.Malicious(ctx, up.Ecosystem, versionName(up.Name, up.NewName), up.Version)
		if err != nil {
			ctxLog(ctx).Warn().Err(err).Str("repo", name.String()).Str("name", up.Name).Str("version", up.Version).Msg("bernard: advisory lookup failed, update skipped")
			// Only this lane is unknown; the other lane's result,
			// malicious or not, stands.
			if l := laneOf(up); !skipped[l].recheck {
				skipped[l] = laneSkip{current: up.Current}
			}
			continue
		}
		if !mal {
			out = append(out, up)
		}
	}
	return out, nil
}

// fittingUpdate returns the first of ups, highest first, that can be applied:
// for a Go module, the first whose go.mod go directive fits the one of the
// module in c.Directory and whose module line is the path it is required as.
// A version whose go.mod cannot be read or declares another path is skipped; a
// done ctx is an error.
func fittingUpdate(ctx context.Context, reg ports.DepsRegistry, name domain.RepoName, c domain.DepCandidate, ups []domain.DepUpdate) (domain.DepUpdate, bool, error) {
	if c.Ecosystem != domain.EcosystemGoMod {
		if len(ups) == 0 {
			return domain.DepUpdate{}, false, nil
		}
		return ups[0], true, nil
	}
	for _, up := range ups {
		if err := ctx.Err(); err != nil {
			return domain.DepUpdate{}, false, err
		}
		dep, err := reg.GoDirective(ctx, versionName(up.Name, up.NewName), up.Version)
		if err != nil {
			if cerr := ctx.Err(); cerr != nil {
				return domain.DepUpdate{}, false, cerr
			}
			if errors.Is(err, domain.ErrModulePathMismatch) {
				ctxLog(ctx).Warn().Err(err).Str("repo", name.String()).Str("name", up.Name).Str("version", up.Version).Msg("bernard: go.mod declares another module path, version skipped")
				continue
			}
			ctxLog(ctx).Warn().Err(err).Str("repo", name.String()).Str("name", up.Name).Str("version", up.Version).Msg("bernard: go.mod lookup failed, version skipped")
			continue
		}
		if domain.GoDirectiveFits(dep, c.GoDirective) {
			return up, true, nil
		}
	}
	return domain.DepUpdate{}, false, nil
}

// errDepsOversize marks a full input larger than its limit.
var errDepsOversize = errors.New("dependency file too large")

// readInputs reads the inputs of one ecosystem and the original content of
// the changed report paths. Full inputs may be up to maxDepsManifestBytes;
// header inputs hold at most ports.DepsHeaderBytes. Changed paths are
// optional (new files) and read in full up to maxReportFileBytes; beyond, only
// one the ecosystem lists as a header input alone (an opaque lockfile) keeps
// its header, any other is errDepsOversize. A path requested several ways is
// read the most complete way. partial lists the paths whose
// content is only a header. Absent optional inputs are left out.
// Errors: domain.ErrNotFound (absent required input), errDepsOversize, or the
// read failure.
func (b *Bernard) readInputs(ctx context.Context, repo domain.RepoID, rev domain.Revision, inputs []ports.DepsInput, changed []domain.TreePath) (files map[domain.TreePath][]byte, partial map[domain.TreePath]bool, err error) {
	wants := map[domain.TreePath]*depsWant{}
	var order []domain.TreePath
	add := func(tp domain.TreePath, w depsWant) {
		prev, ok := wants[tp]
		if !ok {
			wants[tp] = &w
			order = append(order, tp)
			return
		}
		prev.optional = prev.optional && w.optional
		prev.header = prev.header && w.header
		prev.listedHeader = prev.listedHeader || w.listedHeader
		prev.full = prev.full || w.full
		prev.changed = prev.changed || w.changed
	}
	for _, in := range inputs {
		add(in.Path, depsWant{optional: in.Optional, header: in.Header, listedHeader: in.Header, full: !in.Header})
	}
	for _, tp := range changed {
		add(tp, depsWant{optional: true, changed: true})
	}
	files, partial = map[domain.TreePath][]byte{}, map[domain.TreePath]bool{}
	for _, tp := range order {
		w := wants[tp]
		content, header, err := b.readInput(ctx, repo, rev, tp, w)
		if errors.Is(err, domain.ErrNotFound) && w.optional {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		if header {
			partial[tp] = true
		}
		files[tp] = content
	}
	return files, partial, nil
}

// depsWant is how readInputs reads one path, merged over every request of it.
type depsWant struct{ optional, header, listedHeader, full, changed bool }

// readInput reads the path tp the way w asks; header tells that the content
// is only the header of the file.
func (b *Bernard) readInput(ctx context.Context, repo domain.RepoID, rev domain.Revision, tp domain.TreePath, w *depsWant) (content []byte, header bool, err error) {
	var ok bool
	switch {
	case w.changed:
		content, ok, err = b.readDepsFile(ctx, repo, rev, tp, maxReportFileBytes)
		if err == nil && !ok {
			if w.full || !w.listedHeader {
				return nil, false, fmt.Errorf("%w: %s is larger than %d bytes", errDepsOversize, tp, maxReportFileBytes)
			}
			content, err = b.readDepsHeader(ctx, repo, rev, tp)
			return content, true, err
		}
		return content, false, err
	case w.header:
		content, err = b.readDepsHeader(ctx, repo, rev, tp)
		return content, true, err
	default:
		content, ok, err = b.readDepsFile(ctx, repo, rev, tp, maxDepsManifestBytes)
		if err == nil && !ok {
			err = fmt.Errorf("%w: %s is larger than %d bytes", errDepsOversize, tp, maxDepsManifestBytes)
		}
		return content, false, err
	}
}

// readDepsHeader reads at most ports.DepsHeaderBytes of a file of any size.
func (b *Bernard) readDepsHeader(ctx context.Context, repo domain.RepoID, rev domain.Revision, tp domain.TreePath) ([]byte, error) {
	_, rc, err := b.cfg.Reader.OpenBlob(ctx, repo, rev, tp)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", tp, err)
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(io.LimitReader(rc, ports.DepsHeaderBytes))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", tp, err)
	}
	return data, nil
}

// readManifest reads a file; ok is false when it is larger than the limit.
func (b *Bernard) readManifest(ctx context.Context, repo domain.RepoID, rev domain.Revision, tp domain.TreePath) ([]byte, bool, error) {
	return b.readDepsFile(ctx, repo, rev, tp, maxDepsManifestBytes)
}

func (b *Bernard) readDepsFile(ctx context.Context, repo domain.RepoID, rev domain.Revision, tp domain.TreePath, limit int) ([]byte, bool, error) {
	info, rc, err := b.cfg.Reader.OpenBlob(ctx, repo, rev, tp)
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", tp, err)
	}
	defer func() { _ = rc.Close() }()
	if info.Size > int64(limit) {
		return nil, false, nil
	}
	data, err := io.ReadAll(io.LimitReader(rc, int64(limit)+1))
	if err != nil {
		return nil, false, fmt.Errorf("read %s: %w", tp, err)
	}
	if len(data) > limit {
		return nil, false, nil
	}
	return data, true, nil
}

// List returns records with visible batches or a generator, optionally limited to repo.
func (b *Bernard) List(ctx context.Context, p domain.Principal, repo domain.RepoName) ([]domain.RepoDeps, error) {
	if !p.HasOwnerRights() {
		return nil, domain.ErrNotFound
	}
	all, err := b.cfg.Store.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the dependency records: %w", err)
	}
	var out []domain.RepoDeps
	for _, d := range all {
		if (d.Generate == nil && !slices.ContainsFunc(d.Batches, domain.DepBatch.Visible)) || (!repo.IsZero() && d.Repo != repo) {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

// Check runs the check of one repository now and returns its stored record.
func (b *Bernard) Check(ctx context.Context, p domain.Principal, repo domain.RepoName) (domain.RepoDeps, error) {
	if !p.HasOwnerRights() {
		return domain.RepoDeps{}, domain.ErrNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, depsCheckTimeout)
	defer cancel()
	return b.check(ctx, b.cfg.Registry(), repo)
}

// Ignore hides exactly the expected versions from now on.
func (b *Bernard) Ignore(ctx context.Context, p domain.Principal, repo domain.RepoName, key domain.DepBatchKey, expected []domain.DepRef) (domain.RepoDeps, error) {
	if !p.HasOwnerRights() {
		return domain.RepoDeps{}, domain.ErrNotFound
	}
	r, err := lookupRepo(ctx, b.cfg.Meta, repo)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	defer b.repoLock(r.ID)()
	d, err := b.cfg.Store.Get(ctx, r.ID)
	if err != nil {
		return domain.RepoDeps{}, fmt.Errorf("read the dependency record: %w", err)
	}
	if err := depsPrecondition(d, key, expected); err != nil {
		return domain.RepoDeps{}, err
	}
	if err := b.cfg.Store.IgnoreForRepo(ctx, repo, r.ID, expected); err != nil {
		return domain.RepoDeps{}, fmt.Errorf("ignore the updates: %w", err)
	}
	drop := make(map[domain.DepRef]bool, len(expected))
	for _, r := range expected {
		drop[r] = true
	}
	rec, err := b.cfg.Store.MutateForRepo(ctx, repo, r.ID, func(d *domain.RepoDeps) (bool, error) {
		if err := depsPrecondition(*d, key, expected); err != nil {
			return false, err // the record moved since it was read
		}
		_, i, _ := d.Batch(key)
		batch := &d.Batches[i]
		batch.Updates = slices.DeleteFunc(slices.Clone(batch.Updates), func(u domain.DepUpdate) bool { return drop[u.DepRef] })
		if batch.Queued() { // ignored: out of the queue
			batch.State, batch.RunUpdates = domain.DepsIdle, nil
		}
		return true, nil
	})
	if err != nil {
		return domain.RepoDeps{}, fmt.Errorf("remove the ignored updates: %w", err)
	}
	b.changed(ctx, repo, r.ID)
	return rec, nil
}

// depsPrecondition checks that the client saw the pending versions and that no
// job is applying them.
func depsPrecondition(d domain.RepoDeps, key domain.DepBatchKey, expected []domain.DepRef) error {
	batch, _, ok := d.Batch(key)
	if !ok {
		return domain.ErrNotFound
	}
	if batch.State == domain.DepsApplying {
		return fmt.Errorf("%w: dependency updates are being applied", domain.ErrPreconditionFailed)
	}
	if !domain.SameRefs(expected, batch.Refs()) {
		return fmt.Errorf("%w: the pending dependency updates changed, reload and retry", domain.ErrPreconditionFailed)
	}
	return nil
}

// Snooze hides the repository's updates for the configured time.
func (b *Bernard) Snooze(ctx context.Context, p domain.Principal, repo domain.RepoName) (domain.RepoDeps, error) {
	if !p.HasOwnerRights() {
		return domain.RepoDeps{}, domain.ErrNotFound
	}
	r, err := lookupRepo(ctx, b.cfg.Meta, repo)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	defer b.repoLock(r.ID)()
	until := b.cfg.Clock.Now().Add(b.cfg.Snooze)
	rec, err := b.cfg.Store.MutateForRepo(ctx, repo, r.ID, func(d *domain.RepoDeps) (bool, error) {
		d.Repo = repo
		d.SnoozedUntil = until
		return true, nil
	})
	if err != nil {
		return domain.RepoDeps{}, fmt.Errorf("snooze: %w", err)
	}
	b.changed(ctx, repo, r.ID)
	return rec, nil
}

func versionName(name, newName string) string {
	if newName != "" && newName != name {
		return newName
	}
	return name
}
