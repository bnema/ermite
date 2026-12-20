// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	storagepb "bnema.dev/ermite/gen/ermite/storage"
	"bnema.dev/ermite/internal/domain"
)

// The repository ID of a reusable workflow call is stored with it; a call
// stored before the field existed reads back with none (issue #178).
func TestCICallKeepsItsRepoID(t *testing.T) {
	call := &domain.CICall{
		Uses: "owner/lib/.github/workflows/w.yml@main", Path: ".github/workflows/w.yml", Repository: "lib",
		RepoID: "id-lib", Ref: "main", Sha: "abc", YAML: "on: workflow_call\n", Depth: 1, Expanded: true,
	}
	data, err := proto.Marshal(encodeCall(call))
	require.NoError(t, err)
	var stored storagepb.CICall
	require.NoError(t, proto.Unmarshal(data, &stored))
	require.Equal(t, call, decodeCall(&stored))

	old := encodeCall(call)
	old.RepoId = ""
	require.Empty(t, decodeCall(old).RepoID)
}
