// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"context"

	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
)

// UnderRepoLock holds Bernard's per-repository lock while fn runs.
func (b *Bernard) UnderRepoLock(repo domain.RepoName, fn func()) {
	defer b.repoLock(b.idForTest(b.ctx, repo))()
	fn()
}

// SetHoldForTest sets the hold release of b.
func (b *Bernard) SetHoldForTest(h interface {
	ReleaseHold(ctx context.Context, repo domain.RepoName, id domain.RepoID, branch string, sha domain.ObjectID, created bool) error
}) {
	b.cfg.Hold = h
}

// Drain takes every queue step that can be taken now, as the queue loop does.
func (b *Bernard) Drain(ctx context.Context) { b.drain(ctx) }

// OpenNow is Open followed by the drain of the queue: the work Open used to
// do at once. It returns the record after the drain, or the error of the
// last queue step on the batch.
func (b *Bernard) OpenNow(ctx context.Context, p domain.Principal, repo domain.RepoName, key domain.DepBatchKey, expected []domain.DepRef) (domain.RepoDeps, error) {
	if _, err := b.Open(ctx, p, repo, key, expected); err != nil {
		return domain.RepoDeps{}, err
	}
	b.drainMu.Lock()
	b.stepErr = nil
	b.drainMu.Unlock()
	b.drain(ctx)
	b.drainMu.Lock()
	err := b.stepErr
	b.drainMu.Unlock()
	if err != nil {
		return domain.RepoDeps{}, err
	}
	return b.cfg.Store.Get(ctx, b.idForTest(ctx, repo))
}

// idForTest resolves the ID of the repository named repo through cfg.Meta;
// the zero ID when it is unknown.
func (b *Bernard) idForTest(ctx context.Context, repo domain.RepoName) domain.RepoID {
	r, err := b.cfg.Meta.Get(ctx, repo)
	if err != nil {
		return ""
	}
	return r.ID
}

// QueueStepForTest takes one queue step of the batch key of repo, as drain
// does, and returns its error.
func (b *Bernard) QueueStepForTest(ctx context.Context, repo domain.RepoName, key domain.DepBatchKey) error {
	return b.queueStep(ctx, repo, b.idForTest(ctx, repo), key)
}

// SetConcurrencyForTest sets the dependency run limit of b.
func (b *Bernard) SetConcurrencyForTest(n int) { b.cfg.Concurrency = n }

// MetaForTest returns the repository metadata store of b.
func (b *Bernard) MetaForTest() any { return b.cfg.Meta }

// EnableAutoOpenForTest turns cfg.AutoOpen on with placeholder Open ports, so
// that canOpen holds; the queue is not started.
func (b *Bernard) EnableAutoOpenForTest(git ports.MergeGit, repos ports.GitRepos, signer ports.CommitSigner, mrs ports.MergeRequestService, mrst ports.MergeRequestStore) {
	b.cfg.AutoOpen = true
	b.cfg.Git, b.cfg.Repos, b.cfg.Signer, b.cfg.MRs, b.cfg.MRStore = git, repos, signer, mrs, mrst
}

// WriteDraftForTest takes the server step of the batch key of repo as the
// queue does, without the run step.
func (b *Bernard) WriteDraftForTest(ctx context.Context, repo domain.RepoName, key domain.DepBatchKey) (domain.RepoDeps, error) {
	id := b.idForTest(ctx, repo)
	defer b.repoLock(id)()
	d, err := b.cfg.Store.Get(ctx, id)
	if err != nil {
		return domain.RepoDeps{}, err
	}
	batch, _, _ := d.Batch(key)
	return b.writeDraft(ctx, repo, d.RepoID, batch, batch.Refs(), d.Generate)
}

// RestartWithAutoOpenAtForTest builds a fresh Bernard over the same ports.
func (b *Bernard) RestartWithAutoOpenAtForTest(at string) (*Bernard, error) {
	cfg := b.cfg
	cfg.AutoOpenAt = at
	return NewBernard(cfg)
}

// MergeForTest processes a merge and waits for its follow-up check. An
// error reading the record is returned without processing the merge.
func (b *Bernard) MergeForTest(mr domain.MergeRequest) error {
	d, err := b.cfg.Store.Get(b.ctx, b.idForTest(b.ctx, mr.Repo))
	if err != nil {
		return err
	}
	b.onMRDone(mr, true, d.RepoID)
	b.wg.Wait()
	return nil
}

// PushForTest handles a push event as the event watcher does.
func (b *Bernard) PushForTest(e domain.PushEvent) { b.onPush(e) }

// WriteBranchForTest writes changes on the branch of the batch key of repo as
// the publications do, pinned to the repository the record names.
func (b *Bernard) WriteBranchForTest(ctx context.Context, repo domain.RepoName, key domain.DepBatchKey, base, parent, old domain.ObjectID, changes map[domain.TreePath][]byte) (domain.ObjectID, bool, error) {
	id := b.idForTest(ctx, repo)
	defer b.repoLock(id)()
	d, err := b.cfg.Store.Get(ctx, id)
	if err != nil {
		return domain.ObjectID{}, false, err
	}
	batch, _, _ := d.Batch(key)
	return b.writeBranch(ctx, repo, d.RepoID, batch, base, parent, old, changes, nil)
}

// EnsureMRForTest opens or refreshes the merge request of the batch key of
// repo into target, pinned to the repository the record names.
func (b *Bernard) EnsureMRForTest(ctx context.Context, repo domain.RepoName, key domain.DepBatchKey, target string, draft bool) (int64, error) {
	id := b.idForTest(ctx, repo)
	defer b.repoLock(id)()
	d, err := b.cfg.Store.Get(ctx, id)
	if err != nil {
		return 0, err
	}
	batch, _, _ := d.Batch(key)
	return b.ensureMR(ctx, repo, d.RepoID, target, batch, nil, draft)
}

// SettleAllPendingForTest settles the pending heads as Start does.
func (b *Bernard) SettleAllPendingForTest(ctx context.Context) { b.settleAllPending(ctx) }

// MREventForTest handles the event of the end of a merge request as the event
// watcher does, for the repository of ID id.
func (b *Bernard) MREventForTest(mr domain.MergeRequest, merged bool, id domain.RepoID) {
	b.onMREvent(mr, merged, id)
	b.wg.Wait()
}
