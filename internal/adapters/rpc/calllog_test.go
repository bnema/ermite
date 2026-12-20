// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"bnema.dev/zerowrap"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports/mocks"
)

// lockedBuffer is a log output the server and the test share.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// entries returns the log lines with the message msg.
func (l *lockedBuffer) entries(t *testing.T, msg string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(l.b.Bytes()))
	for sc.Scan() {
		var e map[string]any
		require.NoError(t, json.Unmarshal(sc.Bytes(), &e), sc.Text())
		if e["message"] == msg {
			out = append(out, e)
		}
	}
	return out
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// assertKeysOnce fails when a line of the log has a key of keys more than
// once: JSON decoding keeps the last and would hide the duplicate.
func (l *lockedBuffer) assertKeysOnce(t *testing.T, keys ...string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(l.String()), "\n") {
		for _, k := range keys {
			assert.LessOrEqual(t, strings.Count(line, `"`+k+`":`), 1, "%s twice in %s", k, line)
		}
	}
}

// logServer serves cfg with a JSON logger writing to logs in the context of
// every request; a nil logs serves with no logger at all.
func logServer(t *testing.T, cfg Config, logs *lockedBuffer) *httptest.Server {
	t.Helper()
	cfg.Sessions = mocks.NewSessionService(t)
	cfg.SigningKey = mocks.NewSigningKeyService(t)
	srv := httptest.NewUnstartedServer(New(cfg).Handler())
	if logs != nil {
		log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: logs})
		srv.Config.BaseContext = func(net.Listener) context.Context { return zerowrap.WithCtx(context.Background(), log) }
	}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

// connectClient is a Connect client of srv.
func connectClient(srv *httptest.Server) *connect.Client {
	return connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithReadMaxBytes(0)))
}

func gitClient(srv *httptest.Server) ermiteconnect.GitServiceClient {
	return ermiteconnect.NewGitServiceClient(connectClient(srv))
}

// An internal error is logged with the procedure of the call and the
// repository of its request, unary or streamed, and nothing else of the
// request.
func TestInternalErrorLogNamesTheCallAndRepository(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	browse := mocks.NewBrowseService(t)
	demo := mustRepoName(t, "demo")
	browse.EXPECT().GetTree(mock.Anything, domain.Anonymous(), demo, mock.Anything, mock.Anything, false).
		RunAndReturn(func(ctx context.Context, _ domain.Principal, n domain.RepoName, _ domain.Revision, _ domain.TreePath, _ bool) (domain.Tree, error) {
			// A use case names the repository on its own lines.
			log := zerowrap.FromCtx(ctx)
			log.Info().Str("repo", n.String()).Msg("use case line")
			return domain.Tree{}, errors.New("disk on fire")
		}).Once()
	browse.EXPECT().OpenBlob(mock.Anything, domain.Anonymous(), demo, mock.Anything, mock.Anything).
		Return(domain.BlobInfo{}, nil, errors.New("disk on fire")).Once()
	c := gitClient(logServer(t, Config{Browse: browse}, &logs))
	ctx := context.Background()

	_, err := c.GetTree(ctx, &pb.GetTreeRequest{Repo: "demo", Revision: "main", Path: "secret-path"})
	requireCode(t, connect.CodeInternal, err)
	st, err := c.GetBlob(ctx, &pb.GetBlobRequest{Repo: "demo", Path: "secret-path"})
	require.NoError(t, err)
	_, err = st.Receive()
	if errors.Is(err, io.EOF) {
		err = nil
	}
	requireCode(t, connect.CodeInternal, err)
	_ = st.Close()

	failed := logs.entries(t, "api request failed")
	require.Len(t, failed, 2)
	procedures := []string{ermiteconnect.GitServiceGetTreeProcedure, ermiteconnect.GitServiceGetBlobProcedure}
	for i, e := range failed {
		assert.Equal(t, procedures[i], e["procedure"])
		assert.Equal(t, "demo", e["repo"])
		assert.Contains(t, e["error"], "disk on fire")
	}
	calls := logs.entries(t, "api call")
	require.Len(t, calls, 2)
	for i, e := range calls {
		assert.Equal(t, procedures[i], e["procedure"])
		assert.Equal(t, "demo", e["repo"])
	}
	uc := logs.entries(t, "use case line")
	require.Len(t, uc, 1)
	assert.Equal(t, ermiteconnect.GitServiceGetTreeProcedure, uc[0]["procedure"], "a use case line names the call")
	assert.Equal(t, "demo", uc[0]["repo"])
	logs.assertKeysOnce(t, "procedure", "repo")
	assert.NotContains(t, logs.String(), "secret-path", "nothing of the request but its repository")
}

// A repository that is not a valid name is never logged: the call log has the
// procedure and no repo.
func TestCallLogLeavesAnInvalidRepositoryOut(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	c := gitClient(logServer(t, Config{Browse: mocks.NewBrowseService(t)}, &logs))

	_, err := c.GetTree(context.Background(), &pb.GetTreeRequest{Repo: "../x"})
	requireCode(t, connect.CodeInvalidArgument, err)
	calls := logs.entries(t, "api call")
	require.Len(t, calls, 1)
	assert.Equal(t, ermiteconnect.GitServiceGetTreeProcedure, calls[0]["procedure"])
	assert.NotContains(t, calls[0], "repo")
	assert.NotContains(t, logs.String(), "../x")
}

// A client stream has several request messages: its logs name the procedure
// and no repository.
func TestCallLogOfAClientStreamHasNoRepository(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	rel := mocks.NewReleaseService(t)
	rel.EXPECT().UploadAsset(mock.Anything, domain.Anonymous(), mustRepoName(t, "demo"), mock.Anything, mock.Anything).
		Return(domain.ReleaseAsset{}, errors.New("disk on fire")).Once()
	srv := logServer(t, Config{Releases: rel}, &logs)
	c := ermiteconnect.NewReleaseServiceClient(connectClient(srv))

	stream, err := c.UploadReleaseAsset(context.Background())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&pb.UploadReleaseAssetRequest{Repo: "demo", ReleaseId: 7, Name: "a", Size: 1, Data: []byte("x")}))
	_, err = stream.CloseAndReceive()
	requireCode(t, connect.CodeInternal, err)

	for _, msg := range []string{"api request failed", "api call"} {
		e := logs.entries(t, msg)
		require.Len(t, e, 1, msg)
		assert.Equal(t, ermiteconnect.ReleaseServiceUploadReleaseAssetProcedure, e[0]["procedure"], msg)
		assert.NotContains(t, e[0], "repo", msg)
	}
	logs.assertKeysOnce(t, "procedure", "repo")
}

// A panic is logged with the procedure and the repository of the call.
func TestPanicLogNamesTheCall(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	browse := mocks.NewBrowseService(t)
	browse.EXPECT().GetTree(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, false).
		RunAndReturn(func(context.Context, domain.Principal, domain.RepoName, domain.Revision, domain.TreePath, bool) (domain.Tree, error) {
			panic("boom")
		}).Once()
	c := gitClient(logServer(t, Config{Browse: browse}, &logs))

	_, err := c.GetTree(context.Background(), &pb.GetTreeRequest{Repo: "demo"})
	requireCode(t, connect.CodeInternal, err)
	e := logs.entries(t, "api handler panicked")
	require.Len(t, e, 1)
	assert.Equal(t, ermiteconnect.GitServiceGetTreeProcedure, e[0]["procedure"])
	assert.Equal(t, "demo", e[0]["repo"])
	logs.assertKeysOnce(t, "procedure", "repo")
}

// A server whose context carries no logger serves the calls all the same.
func TestCallsWithoutALogger(t *testing.T) {
	t.Parallel()
	browse := mocks.NewBrowseService(t)
	browse.EXPECT().GetTree(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, false).
		Return(domain.Tree{}, errors.New("disk on fire")).Once()
	browse.EXPECT().ListPaths(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		Return(domain.PathList{}, nil).Once()
	c := gitClient(logServer(t, Config{Browse: browse}, nil))

	_, err := c.GetTree(context.Background(), &pb.GetTreeRequest{Repo: "demo"})
	requireCode(t, connect.CodeInternal, err)
	_, err = c.ListPaths(context.Background(), &pb.ListPathsRequest{Repo: "demo"})
	require.NoError(t, err)
}
