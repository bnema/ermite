// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"context"

	kv "bnema.dev/ermite-kv"

	"bnema.dev/ermite/internal/domain"
)

// repoIDIn is the ID of the repository named repo, or "" when there is none.
func repoIDIn(db *kv.DB, repo domain.RepoName) domain.RepoID {
	item, ok := db.Get(context.Background(), repoKey(repo))
	if !ok {
		return ""
	}
	rec, err := decodeRepo(item.Value)
	if err != nil {
		return ""
	}
	return rec.ID
}

// RepoIDForTest is the ID of the repository named repo, or "" when there is
// none, for the writes pinned to it.
func (m *MergeRequests) RepoIDForTest(repo domain.RepoName) domain.RepoID {
	return repoIDIn(m.db, repo)
}

// RepoIDForTest is MergeRequests.RepoIDForTest for the issues.
func (i *Issues) RepoIDForTest(repo domain.RepoName) domain.RepoID { return repoIDIn(i.db, repo) }

// RepoIDForTest is MergeRequests.RepoIDForTest for the pending issues.
func (s *PendingIssues) RepoIDForTest(repo domain.RepoName) domain.RepoID {
	return repoIDIn(s.db, repo)
}

// RepoIDForTest is MergeRequests.RepoIDForTest for the issue links.
func (l *IssueLinks) RepoIDForTest(repo domain.RepoName) domain.RepoID { return repoIDIn(l.db, repo) }
