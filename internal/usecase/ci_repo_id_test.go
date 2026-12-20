// SPDX-License-Identifier: AGPL-3.0-or-later

package usecase

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// repoIdentity is what a github context says about the identity of its
// repository: github.repository_id and event.repository id and node_id.
type repoIdentity struct {
	contextID string
	eventID   json.Number
	nodeID    string
}

func contextIdentity(t *testing.T, c *CI, name string, id domain.RepoID) repoIdentity {
	t.Helper()
	n, err := domain.ParseRepoName(name)
	require.NoError(t, err)
	repo := domain.Repo{Name: n, ID: id, Visibility: domain.VisibilityPrivate}
	run := domain.CIRun{Repo: n, ID: 1, Ref: "refs/heads/main"}
	payload := map[string]any{"repository": c.repoObj(repo, c.urls(repo), "main", run.CreatedAt)}
	var gh struct {
		RepositoryID string `json:"repository_id"`
		Event        struct {
			Repository struct {
				ID     json.Number `json:"id"`
				NodeID string      `json:"node_id"`
			} `json:"repository"`
		} `json:"event"`
	}
	require.NoError(t, json.Unmarshal([]byte(c.githubContext(repo, run, ghEvent{name: "push", payload: payload})), &gh))
	return repoIdentity{contextID: gh.RepositoryID, eventID: gh.Event.Repository.ID, nodeID: gh.Event.Repository.NodeID}
}

// The repository identity of CI follows the repository ID: a rename keeps
// it, a repository deleted and recreated under the same name gets a new one.
func TestCIRepositoryIdentityFollowsTheID(t *testing.T) {
	t.Parallel()
	c := &CI{cfg: CIConfig{Owner: "owner", PublicURL: "https://forge.test"}}
	first, second := domain.NewRepoID(), domain.NewRepoID()

	before := contextIdentity(t, c, "proj", first)
	assert.Equal(t, string(first), before.contextID, "github.repository_id is the repository ID")
	assert.Equal(t, json.Number(strconv.FormatInt(repoNumber(first), 10)), before.eventID, "event.repository.id is derived from the ID")
	assert.Equal(t, nodeID("010", "Repository", repoNumber(first)), before.nodeID)

	assert.Equal(t, before, contextIdentity(t, c, "renamed", first), "a rename keeps the identity")

	recreated := contextIdentity(t, c, "proj", second)
	assert.NotEqual(t, before.contextID, recreated.contextID)
	assert.NotEqual(t, before.eventID, recreated.eventID)
	assert.NotEqual(t, before.nodeID, recreated.nodeID)
}
