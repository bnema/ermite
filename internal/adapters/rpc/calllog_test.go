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

// An internal error is logged with the procedure of the call and the
// repository of its request, unary or streamed, and nothing else of the
// request.
func TestInternalErrorLogNamesTheCallAndRepository(t *testing.T) {
	t.Parallel()
	var logs lockedBuffer
	browse := mocks.NewBrowseService(t)
	demo := mustRepoName(t, "demo")
	browse.EXPECT().GetTree(mock.Anything, domain.Anonymous(), demo, mock.Anything, mock.Anything, false).
		Return(domain.Tree{}, errors.New("disk on fire")).Once()
	browse.EXPECT().OpenBlob(mock.Anything, domain.Anonymous(), demo, mock.Anything, mock.Anything).
		Return(domain.BlobInfo{}, nil, errors.New("disk on fire")).Once()

	srv := httptest.NewUnstartedServer(New(Config{Browse: browse, Sessions: mocks.NewSessionService(t), SigningKey: mocks.NewSigningKeyService(t)}).Handler())
	log := zerowrap.New(zerowrap.Config{Level: "debug", Format: "json", Output: &logs})
	srv.Config.BaseContext = func(net.Listener) context.Context { return zerowrap.WithCtx(context.Background(), log) }
	srv.Start()
	t.Cleanup(srv.Close)
	c := ermiteconnect.NewGitServiceClient(connect.NewClient(connecthttp.NewTransport(srv.Client(), srv.URL, connecthttp.WithReadMaxBytes(0))))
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
		assert.Equal(t, procedures[i], e["procedure"], "the call log names the procedure once")
		assert.Equal(t, "demo", e["repo"])
	}
	logs.mu.Lock()
	defer logs.mu.Unlock()
	assert.NotContains(t, logs.b.String(), "secret-path", "nothing of the request but its repository")
}

