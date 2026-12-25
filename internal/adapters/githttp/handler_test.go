// SPDX-License-Identifier: AGPL-3.0-or-later

package githttp_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/adapters/githttp"
	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// cgiScript is a stand-in for git-http-backend: it answers with the
// environment and the body it received. Like Git, it reads the whole request
// before it answers (net/http cannot read a request body once the response
// has started).
//
// The script is written once, in TestMain, before any test runs: writing an
// executable while parallel tests fork lets a child inherit the open write
// descriptor, and exec then fails with ETXTBSY (golang/go#22315).
func cgiScript(t *testing.T) string {
	t.Helper()
	require.NotEmpty(t, backendScript, "TestMain writes the backend script")
	return backendScript
}

var backendScript string

func TestMain(m *testing.M) {
	os.Exit(runWithBackendScript(m))
}

func runWithBackendScript(m *testing.M) int {
	dir, err := os.MkdirTemp("", "githttp-backend")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	backendScript = filepath.Join(dir, "backend")
	body := "#!/bin/sh\nin=$(mktemp)\ncat > \"$in\"\nprintf 'Content-Type: text/plain\\r\\n\\r\\n'\nenv | sort\nprintf '\\n--body--\\n'\ncat \"$in\"\nrm -f \"$in\"\n"
	if err := os.WriteFile(backendScript, []byte(body), 0o755); err != nil {
		panic(err)
	}
	return m.Run()
}

type rig struct {
	h       *githttp.Handler
	srv     *httptest.Server
	pushes  *mocks.PushService
	backend *mocks.GitBackend
	hooks   *mocks.HookTokens
	auth    *mocks.AuthService

	pushFlags  []bool
	backendErr error

	mu        sync.Mutex // guards what the mocks record while the server runs
	pushErr   error      // what Pushes.Open answers a named caller
	pushCalls []bool     // the create flag of each Pushes.Open
	authCalls int        // Authenticator.Authenticate calls
	released  int        // hook tokens released
	hookRepo  domain.RepoName
}

func (r *rig) setPushErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushErr = err
}

func (r *rig) takePushCalls() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.pushCalls
	r.pushCalls = nil
	return c
}

func (r *rig) authenticateCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.authCalls
}

func (r *rig) releasedTokens() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.released
}

func (r *rig) hookedRepo() domain.RepoName {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hookRepo
}

// stubUseCases answers like the use cases behind the handler: a root and a
// reader token, a public repository "pub" (ID pub-id), a private one "priv"
// (ID priv-id), and a public one "gone" whose ID the backend no longer knows.
func (r *rig) stubUseCases(repos *mocks.RepoLookup) {
	r.auth.EXPECT().Authenticate(mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, secret string) (domain.Principal, error) {
			r.mu.Lock()
			r.authCalls++
			r.mu.Unlock()
			switch secret {
			case "root-secret":
				return domain.Root(), nil
			case "reader-secret":
				return domain.TokenPrincipal(domain.Token{ID: "rd", Scopes: []domain.Scope{domain.ScopeRepoRead}}), nil
			}
			return domain.Principal{}, domain.ErrUnauthenticated
		}).Maybe()

	repos.EXPECT().Get(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, n domain.RepoName) (domain.Repo, error) {
			switch n.String() {
			case "pub":
				return domain.Repo{ID: "pub-id", Name: n, Visibility: domain.VisibilityPublic}, nil
			case "gone":
				return domain.Repo{ID: "gone-id", Name: n, Visibility: domain.VisibilityPublic}, nil
			case "priv":
				if p.Allows(domain.ScopeRepoRead, n, "priv-id") {
					return domain.Repo{ID: "priv-id", Name: n, Visibility: domain.VisibilityPrivate}, nil
				}
			}
			return domain.Repo{}, domain.ErrNotFound
		}).Maybe()

	// Former names: old-pub of pub, old-priv of priv (readable like it), and
	// old-boom, whose lookup fails.
	repos.EXPECT().CurrentName(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, n domain.RepoName) (domain.RepoName, error) {
			switch n.String() {
			case "old-pub":
				return domain.ParseRepoName("pub")
			case "old-priv":
				priv, err := domain.ParseRepoName("priv")
				if err == nil && p.Allows(domain.ScopeRepoRead, priv, "priv-id") {
					return priv, nil
				}
			case "old-boom":
				return domain.RepoName{}, errBoom{}
			}
			return domain.RepoName{}, domain.ErrNotFound
		}).Maybe()

	r.pushes.EXPECT().Open(mock.Anything, mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, p domain.Principal, _ domain.RepoName, create bool) (domain.RepoID, error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.pushCalls = append(r.pushCalls, create)
			if p.IsAnonymous() {
				return "", domain.ErrUnauthenticated
			}
			if r.pushErr != nil {
				return "", r.pushErr
			}
			return domain.RepoID("hook-repo"), nil
		}).Maybe()

	r.hooks.EXPECT().Register(mock.Anything, mock.Anything, domain.RepoID("hook-repo"), mock.Anything).RunAndReturn(
		func(_ context.Context, n domain.RepoName, _ domain.RepoID, _ domain.Principal) (string, func()) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.hookRepo = n
			return "hook-token", func() { r.mu.Lock(); r.released++; r.mu.Unlock() }
		}).Maybe()
	r.hooks.EXPECT().Socket().Return("/run/hook.sock").Maybe()
}

// backendDirs are the directories the backend of the rig knows, by
// repository ID, named unlike the repositories: the handler must take the one
// the backend gives.
var backendDirs = map[domain.RepoID]string{
	"pub-id": "@pub-id.git", "priv-id": "@priv-id.git", "hook-repo": "@hook-repo.git",
}

func newRig(t *testing.T, mut func(*githttp.Config)) *rig {
	t.Helper()
	r := &rig{
		pushes: mocks.NewPushService(t), backend: mocks.NewGitBackend(t),
		hooks: mocks.NewHookTokens(t), auth: mocks.NewAuthService(t),
	}
	repos := mocks.NewRepoLookup(t)
	r.stubUseCases(repos)
	cfg := githttp.Config{
		Auth: r.auth, Repos: repos, Pushes: r.pushes, Backend: r.backend, Hooks: r.hooks, Owner: "acme",
	}
	script := cgiScript(t)
	r.backend.EXPECT().HTTPBackend(mock.Anything, mock.Anything, mock.Anything).RunAndReturn(
		func(_ context.Context, id domain.RepoID, push bool) (ports.HTTPBackend, error) {
			r.pushFlags = append(r.pushFlags, push)
			if r.backendErr != nil {
				return ports.HTTPBackend{}, r.backendErr
			}
			dir, ok := backendDirs[id]
			if !ok {
				return ports.HTTPBackend{}, domain.ErrNotFound
			}
			return ports.HTTPBackend{Path: script, Dir: filepath.Dir(script), Env: []string{"PATH=/usr/bin:/bin", "GIT_PROJECT_ROOT=/x"}, RepoPath: dir}, nil
		}).Maybe()
	if mut != nil {
		mut(&cfg)
	}
	r.h = githttp.New(cfg)
	mux := http.NewServeMux()
	for _, p := range slices.Concat(githttp.Patterns, githttp.OwnerPatterns("acme"), githttp.OwnerPatterns("ACME")) {
		mux.Handle(p, r.h)
	}
	r.srv = httptest.NewServer(mux)
	t.Cleanup(r.srv.Close)
	return r
}

func (r *rig) do(t *testing.T, method, path, user, pass string, body io.Reader, hdr map[string]string) (int, string, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, r.srv.URL+path, body)
	require.NoError(t, err)
	if pass != "" {
		req.SetBasicAuth(user, pass)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	// not http.DefaultClient: the Close of any httptest server drops the idle
	// connections of its transport, under the requests of parallel tests
	resp, err := r.srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b), resp.Header
}

func envOf(body string) map[string]string {
	head, _, _ := strings.Cut(body, "\n--body--\n")
	m := map[string]string{}
	for _, l := range strings.Split(head, "\n") {
		k, v, ok := strings.Cut(l, "=")
		if ok {
			m[k] = v
		}
	}
	return m
}

func TestHandlerRoutesAndStatuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		method string
		path   string
		pass   string
		want   int
		auth   bool // expects a WWW-Authenticate challenge
	}{
		{"public, anonymous", "GET", "/pub.git/info/refs?service=git-upload-pack", "", 200, false},
		{"public without .git", "GET", "/pub/info/refs?service=git-upload-pack", "", 200, false},
		{"private, anonymous", "GET", "/priv.git/info/refs?service=git-upload-pack", "", 401, true},
		{"missing, anonymous", "GET", "/none.git/info/refs?service=git-upload-pack", "", 401, true},
		{"private, reader", "GET", "/priv.git/info/refs?service=git-upload-pack", "reader-secret", 200, false},
		{"private, wrong token", "GET", "/priv.git/info/refs?service=git-upload-pack", "bad", 401, true},
		{"missing, valid token", "GET", "/none.git/info/refs?service=git-upload-pack", "root-secret", 404, false},
		{"invalid name", "GET", "/Bad.git/info/refs?service=git-upload-pack", "root-secret", 404, false},
		{"name ending in .git.git", "GET", "/x.git.git/info/refs?service=git-upload-pack", "root-secret", 404, false},
		{"no service", "GET", "/pub.git/info/refs", "", 404, false},
		{"unknown service", "GET", "/pub.git/info/refs?service=git-evil", "", 404, false},
		{"HEAD file", "GET", "/pub.git/HEAD", "", 404, false},
		{"objects", "GET", "/pub.git/objects/info/packs", "", 404, false},
		{"upload-pack wrong method", "GET", "/pub.git/git-upload-pack", "", 405, false},
		{"info/refs wrong method", "POST", "/pub.git/info/refs?service=git-upload-pack", "", 405, false},
		{"receive-pack, anonymous", "GET", "/pub.git/info/refs?service=git-receive-pack", "", 401, true},
		{"receive-pack, root", "GET", "/pub.git/info/refs?service=git-receive-pack", "root-secret", 200, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil) // a rig per subtest: its mocks record without locking
			user := ""
			if tt.pass != "" {
				user = "whatever" // the username is ignored
			}
			code, _, hdr := r.do(t, tt.method, tt.path, user, tt.pass, nil, nil)
			assert.Equal(t, tt.want, code)
			if tt.auth {
				assert.Equal(t, `Basic realm="ermite"`, hdr.Get("WWW-Authenticate"))
			} else {
				assert.Empty(t, hdr.Get("WWW-Authenticate"))
			}
		})
	}
}

func TestHandlerPushAuthorizationAnswers(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	get := func() int {
		code, _, _ := r.do(t, "GET", "/p.git/info/refs?service=git-receive-pack", "u", "root-secret", nil, nil)
		return code
	}
	assert.Equal(t, 200, get())
	r.setPushErr(domain.ErrForbidden)
	assert.Equal(t, 403, get())
	r.setPushErr(domain.ErrNotFound)
	assert.Equal(t, 404, get())
	r.setPushErr(domain.ErrUnauthenticated)
	assert.Equal(t, 401, get())
	r.setPushErr(errBoom{})
	assert.Equal(t, 500, get())

	// Only the first request of a push may create.
	r.setPushErr(nil)
	r.takePushCalls()
	r.do(t, "GET", "/p.git/info/refs?service=git-receive-pack", "u", "root-secret", nil, nil)
	r.do(t, "POST", "/p.git/git-receive-pack", "u", "root-secret", strings.NewReader("0000"), map[string]string{"Content-Type": "application/x-git-receive-pack-request"})
	assert.Equal(t, []bool{true, false}, r.takePushCalls())
	// Reads never reach the push use case.
	r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Empty(t, r.takePushCalls())
}

type errBoom struct{}

func (errBoom) Error() string { return "boom with /internal/detail" }

func TestHandlerBackendEnvironment(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	hdr := map[string]string{
		"Cookie":              "session=secret",
		"Proxy-Authorization": "Basic proxy-should-not-leak",
		"Git-Protocol":        "version=2",
		"Content-Type":        "application/x-git-receive-pack-request",
		"X-Forwarded-For":     "1.2.3.4",
		"X-Auth-Token":        "arbitrary-header-secret",
		"Accept":              "application/x-git-upload-pack-result",
		"User-Agent":          "git/2.50",
	}

	// A read: no hook environment.
	code, body, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "u", "root-secret", nil, hdr)
	require.Equal(t, 200, code)
	e := envOf(body)
	assert.Equal(t, "/@pub-id.git/info/refs", e["PATH_INFO"], "the directory of the ID")
	assert.Equal(t, "service=git-upload-pack", e["QUERY_STRING"])
	assert.Equal(t, "version=2", e["HTTP_GIT_PROTOCOL"])
	assert.Equal(t, "/x", e["GIT_PROJECT_ROOT"], "the backend environment is used")
	assert.NotContains(t, e, "ERMITE_HOOK_TOKEN")
	assert.NotContains(t, body, "should-not-leak")
	assert.NotContains(t, body, "root-secret")
	assert.NotContains(t, body, base64.StdEncoding.EncodeToString([]byte("u:root-secret")), "the Authorization header is not passed on")
	assert.NotContains(t, body, "session=secret")
	assert.NotContains(t, e, "HTTP_AUTHORIZATION")
	assert.NotContains(t, e, "HTTP_PROXY_AUTHORIZATION")
	assert.NotContains(t, e, "HTTP_COOKIE")
	assert.Equal(t, "application/x-git-upload-pack-result", e["HTTP_ACCEPT"])
	assert.Equal(t, "git/2.50", e["HTTP_USER_AGENT"])
	assert.Equal(t, []bool{false}, r.pushFlags)

	// A receive-pack POST gets the hook environment and releases the token.
	code, _, _ = r.do(t, "POST", "/Pub.git/git-receive-pack", "u", "root-secret", strings.NewReader("PACKDATA"), hdr)
	assert.Equal(t, 404, code, "invalid name")
	code, body, _ = r.do(t, "POST", "/pub.git/git-receive-pack", "u", "root-secret", strings.NewReader("PACKDATA"), hdr)
	require.Equal(t, 200, code)
	e = envOf(body)
	assert.Equal(t, "hook-token", e["ERMITE_HOOK_TOKEN"])
	assert.Equal(t, "/run/hook.sock", e["ERMITE_HOOK_SOCKET"])
	assert.Equal(t, "/@hook-repo.git/git-receive-pack", e["PATH_INFO"], "the directory of the ID Open returned")
	assert.Equal(t, "8", e["CONTENT_LENGTH"])
	assert.True(t, strings.HasSuffix(body, "\n--body--\nPACKDATA"), "the body reaches the backend")
	assert.NotContains(t, body, "root-secret")
	assert.NotContains(t, body, "arbitrary-header-secret", "only allowlisted headers reach the backend, and so its hooks")
	assert.NotContains(t, e, "HTTP_X_AUTH_TOKEN")
	assert.NotContains(t, e, "HTTP_X_FORWARDED_FOR")
	assert.Equal(t, 1, r.releasedTokens(), "the hook token is revoked when the request ends")
	assert.Equal(t, "pub", r.hookedRepo().String())

	// The info/refs advertisement of a push does not register a hook token.
	r.do(t, "GET", "/pub.git/info/refs?service=git-receive-pack", "u", "root-secret", nil, nil)
	assert.Equal(t, 1, r.releasedTokens())
}

func TestHandlerNormalizesRepositoryPath(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	_, body, _ := r.do(t, "GET", "/pub/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Equal(t, "/@pub-id.git/info/refs", envOf(body)["PATH_INFO"], "the backend sees the directory of the ID")
}

// A repository whose ID the backend no longer knows (deleted meanwhile)
// answers 404 without running the backend.
func TestHandlerUnknownIDIsNotFound(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	code, body, _ := r.do(t, "GET", "/gone.git/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Equal(t, 404, code)
	assert.Equal(t, "not found\n", body, "the backend did not run")
	assert.Equal(t, []bool{false}, r.pushFlags)

	code, body, _ = r.do(t, "POST", "/gone.git/git-upload-pack", "", "", strings.NewReader("0000"), nil)
	assert.Equal(t, 404, code)
	assert.Equal(t, "not found\n", body)
}

func TestHandlerChunkedBodyIsStreamed(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	payload := strings.Repeat("x", 300_000)
	// An io.Reader of unknown length makes the client send chunked.
	body := io.MultiReader(strings.NewReader(payload))
	code, out, _ := r.do(t, "POST", "/pub.git/git-upload-pack", "", "", body, map[string]string{"Content-Type": "application/x-git-upload-pack-request"})
	require.Equal(t, 200, code)
	e := envOf(out)
	assert.NotContains(t, e, "CONTENT_LENGTH", "the length is unknown to the backend: the body is streamed, not buffered")
	assert.NotContains(t, e, "HTTP_TRANSFER_ENCODING")
	_, got, _ := strings.Cut(out, "\n--body--\n")
	assert.Equal(t, len(payload), len(got))
	assert.True(t, payload == got, "the body arrives intact")
}

func TestHandlerBodyLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *githttp.Config) { c.MaxBodyBytes = 1000 })
	big := strings.Repeat("x", 5000)
	code, _, _ := r.do(t, "POST", "/pub.git/git-receive-pack", "u", "root-secret", strings.NewReader(big), nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, code, "declared length over the limit")

	// A chunked body has no declared length: it is cut off at the limit, so
	// the backend sees at most the limit and never the rest.
	code, out, _ := r.do(t, "POST", "/pub.git/git-receive-pack", "u", "root-secret", io.MultiReader(strings.NewReader(big)), nil)
	_, got, _ := strings.Cut(out, "\n--body--\n")
	assert.LessOrEqual(t, len(got), 1000, "the body is cut off at the limit (status %d)", code)
	assert.NotEqual(t, big, got)

	code, _, _ = r.do(t, "POST", "/pub.git/git-receive-pack", "u", "root-secret", strings.NewReader("ok"), nil)
	assert.Equal(t, 200, code)
}

func TestHandlerUploadPackBodyIsBoundedBelowThePushLimit(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil) // the push limit is 4 GiB
	big := strings.NewReader(strings.Repeat("x", 64<<20+1))
	code, _, _ := r.do(t, "POST", "/pub.git/git-upload-pack", "", "", big, nil)
	assert.Equal(t, http.StatusRequestEntityTooLarge, code, "a fetch request is a short list of wants")
}

func TestHandlerGzipDecompressionIsBounded(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *githttp.Config) { c.MaxBodyBytes = 1024 })

	compress := func(t *testing.T, data string) []byte {
		t.Helper()
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		_, err := io.WriteString(gz, data)
		require.NoError(t, err)
		require.NoError(t, gz.Close())
		return buf.Bytes()
	}

	// Normal gzip body within limit arrives decompressed and without Content-Encoding.
	small := "0032want 0000000000000000000000000000000000000000\n0000"
	code, out, _ := r.do(t, "POST", "/pub.git/git-upload-pack", "", "", bytes.NewReader(compress(t, small)),
		map[string]string{"Content-Encoding": "gzip"})
	require.Equal(t, http.StatusOK, code)
	e := envOf(out)
	assert.NotContains(t, e, "HTTP_CONTENT_ENCODING", "handler must strip Content-Encoding after decompressing")
	assert.NotContains(t, e, "CONTENT_LENGTH")
	_, got, _ := strings.Cut(out, "\n--body--\n")
	assert.Equal(t, small, got)

	// Gzip bomb: tiny compressed payload (< 1024 bytes) that expands to 64 KiB must be cut off at limit.
	bomb := compress(t, strings.Repeat("A", 64*1024))
	require.Less(t, len(bomb), 1024, "compressed payload itself is well under the limit")
	code, out, _ = r.do(t, "POST", "/pub.git/git-upload-pack", "", "", bytes.NewReader(bomb),
		map[string]string{"Content-Encoding": "GZIP"})
	_, got, _ = strings.Cut(out, "\n--body--\n")
	assert.LessOrEqual(t, len(got), 1024, "decompressed body must be bounded at limit (status %d)", code)
	assert.NotEqual(t, 64*1024, len(got))

	// Invalid gzip payload returns 400 Bad Request.
	code, _, _ = r.do(t, "POST", "/pub.git/git-upload-pack", "", "", strings.NewReader("not-gzip"),
		map[string]string{"Content-Encoding": "gzip"})
	assert.Equal(t, http.StatusBadRequest, code)

	// Unsupported or stacked Content-Encoding returns 415 Unsupported Media Type.
	for _, enc := range []string{"deflate", "br", "gzip, gzip"} {
		code, _, _ = r.do(t, "POST", "/pub.git/git-upload-pack", "", "", strings.NewReader("x"),
			map[string]string{"Content-Encoding": enc})
		assert.Equal(t, http.StatusUnsupportedMediaType, code, "encoding %q", enc)
	}
}

func TestHandlerServiceQuery(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	for _, q := range []string{
		"service=git-upload-pack&service=git-receive-pack",
		"service=git-upload-pack&service=git-upload-pack",
		"service=git-upload-pack&service=",
		"service=",
	} {
		code, _, _ := r.do(t, "GET", "/pub.git/info/refs?"+q, "u", "root-secret", nil, nil)
		assert.Equal(t, 404, code, q)
	}
	// Other parameters do not reach the backend; the service is rebuilt.
	code, body, _ := r.do(t, "GET", "/pub.git/info/refs?x=1&service=git-upload-pack&y=%0a", "", "", nil, nil)
	require.Equal(t, 200, code)
	assert.Equal(t, "service=git-upload-pack", envOf(body)["QUERY_STRING"])
}

func TestHandlerGitProtocolHeader(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	tests := []struct {
		value string
		want  string
	}{
		{"version=2", "version=2"},
		{"version=1", "version=1"},
		{"version=2:object-format=sha1", "version=2:object-format=sha1"},
		{"VERSION=2", ""},
		{"version=2;rm", ""},
		{"version", ""},
		{"version=2:", ""},
		{"a=b c", ""},
		{"version=" + strings.Repeat("2", 200), ""},
	}
	for _, tt := range tests {
		_, body, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, map[string]string{"Git-Protocol": tt.value})
		e := envOf(body)
		if tt.want == "" {
			assert.NotContains(t, e, "HTTP_GIT_PROTOCOL", tt.value)
		} else {
			assert.Equal(t, tt.want, e["HTTP_GIT_PROTOCOL"], tt.value)
		}
	}
}

func TestHandlerDoesNotInheritTheProcessEnvironment(t *testing.T) {
	t.Setenv("LD_LIBRARY_PATH", "/evil/lib")
	t.Setenv("ERMITE_ADMIN_TOKEN", "must-not-leak")
	r := newRig(t, nil)
	_, body, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, nil)
	e := envOf(body)
	assert.Empty(t, e["LD_LIBRARY_PATH"], "net/http/cgi inherits it by default")
	assert.NotContains(t, body, "must-not-leak")
}

func TestHandlerBackendFailure(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	r.backendErr = io.ErrUnexpectedEOF
	code, body, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Equal(t, 500, code)
	assert.NotContains(t, body, "EOF", "no internal detail in the response")
	assert.NotContains(t, body, "GIT_PROJECT_ROOT", "the backend did not run")
	assert.NotContains(t, body, "--body--", "the backend did not run")
}

func TestHandlerLimiter(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *githttp.Config) { c.Limiter = clientlimit.NewLimiter(nil) })
	for i := range clientlimit.MaxFailures {
		code, _, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "u", "wrong", nil, nil)
		require.Equal(t, 401, code, i)
	}
	code, _, hdr := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "u", "root-secret", nil, nil)
	assert.Equal(t, 429, code)
	assert.NotEmpty(t, hdr.Get("Retry-After"))
	// A blocked request does not even reach the authenticator.
	n := r.authenticateCalls()
	r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "u", "root-secret", nil, nil)
	assert.Equal(t, n, r.authenticateCalls())
}

func TestHandlerLimiterTrustedProxyViaConfig(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *githttp.Config) {
		c.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}
	})
	for range clientlimit.MaxFailures {
		r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "u", "wrong", nil, map[string]string{"X-Forwarded-For": "198.51.100.1"})
	}
	code, _, _ := r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, map[string]string{"X-Forwarded-For": "198.51.100.1"})
	assert.Equal(t, 429, code)
	code, _, _ = r.do(t, "GET", "/pub.git/info/refs?service=git-upload-pack", "", "", nil, map[string]string{"X-Forwarded-For": "198.51.100.2"})
	assert.Equal(t, 200, code)
}

// The clone URL of GitHub-shaped clients, /<owner>/<repo>, with or without .git:
// served for the owner of the forge, 404 for anyone else and for what is not a
// Git path.
func TestHandlerServesTheOwnerForm(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, method, path, pass string
		want                     int
	}{
		{"owner, no suffix", "GET", "/acme/pub/info/refs?service=git-upload-pack", "", 200},
		{"owner, .git", "GET", "/acme/pub.git/info/refs?service=git-upload-pack", "", 200},
		{"owner, private, reader", "GET", "/acme/priv/info/refs?service=git-upload-pack", "reader-secret", 200},
		{"owner, private, anonymous", "GET", "/acme/priv/info/refs?service=git-upload-pack", "", 401},
		{"owner, push, root", "GET", "/acme/pub/info/refs?service=git-receive-pack", "root-secret", 200},
		{"upload-pack", "POST", "/acme/pub/git-upload-pack", "", 200},
		{"other owner", "GET", "/other/pub/info/refs?service=git-upload-pack", "root-secret", 404},
		{"owner case does not matter", "GET", "/ACME/pub/info/refs?service=git-upload-pack", "root-secret", 200},
		{"too deep", "GET", "/acme/pub/x/info/refs?service=git-upload-pack", "root-secret", 404},
		{"no repository", "GET", "/acme/info/refs?service=git-upload-pack", "root-secret", 404},
		{"empty repository", "GET", "/acme//info/refs?service=git-upload-pack", "root-secret", 404},
		{"invalid repository", "GET", "/acme/Bad/info/refs?service=git-upload-pack", "root-secret", 404},
		{"owner, wrong method", "POST", "/acme/pub/info/refs?service=git-upload-pack", "", 405},
		{"owner, not a git path", "GET", "/acme/pub/HEAD", "", 404},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t, nil)
			user := ""
			if tt.pass != "" {
				user = "x-access-token"
			}
			code, _, _ := r.do(t, tt.method, tt.path, user, tt.pass, nil, nil)
			assert.Equal(t, tt.want, code)
		})
	}
}

// Without an owner configured only the plain form is served.
func TestHandlerWithoutOwnerServesThePlainFormOnly(t *testing.T) {
	t.Parallel()
	r := newRig(t, func(c *githttp.Config) { c.Owner = "" })
	code, _, _ := r.do(t, "GET", "/acme/pub/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Equal(t, 404, code)
	code, _, _ = r.do(t, "GET", "/pub/info/refs?service=git-upload-pack", "", "", nil, nil)
	assert.Equal(t, 200, code)
}

func TestHandlerBearerAndMalformedAuthorization(t *testing.T) {
	t.Parallel()
	r := newRig(t, nil)
	path := "/priv.git/info/refs?service=git-upload-pack"
	code, _, _ := r.do(t, "GET", path, "", "", nil, map[string]string{"Authorization": "Bearer reader-secret"})
	assert.Equal(t, 200, code)
	code, _, _ = r.do(t, "GET", path, "", "", nil, map[string]string{"Authorization": "bearer reader-secret"})
	assert.Equal(t, 200, code, "the scheme is case-insensitive")
	code, _, _ = r.do(t, "GET", path, "", "", nil, map[string]string{"Authorization": "token reader-secret"})
	assert.Equal(t, 200, code, "GitHub's own scheme")
	for _, h := range []string{"Basic !!!notbase64", "Digest abc", "Bearer", "garbage"} {
		code, _, _ := r.do(t, "GET", path, "", "", nil, map[string]string{"Authorization": h})
		assert.Equal(t, 401, code, h)
	}
	// An empty password is a failed attempt, not anonymous access.
	req, _ := http.NewRequest("GET", r.srv.URL+"/pub.git/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("u", "")
	resp, err := r.srv.Client().Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 401, resp.StatusCode)
}

func TestHandlerUsesTheFailureLimiter(t *testing.T) {
	t.Parallel()
	path := "/pub.git/info/refs?service=git-upload-pack"
	t.Run("a blocked client is refused before authentication", func(t *testing.T) {
		t.Parallel()
		limiter := mocks.NewFailureLimiter(t)
		limiter.EXPECT().Blocked(mock.Anything, "127.0.0.1").Return(true, 3*time.Second).Once()
		r := newRig(t, func(c *githttp.Config) { c.Limiter = limiter })
		code, _, hdr := r.do(t, "GET", path, "u", "root-secret", nil, nil)
		assert.Equal(t, 429, code)
		assert.Equal(t, "3", hdr.Get("Retry-After"))
		assert.Zero(t, r.authenticateCalls())
	})
	t.Run("an invalid secret is recorded as a failure", func(t *testing.T) {
		t.Parallel()
		limiter := mocks.NewFailureLimiter(t)
		limiter.EXPECT().Blocked(mock.Anything, "127.0.0.1").Return(false, time.Duration(0)).Once()
		limiter.EXPECT().Fail(mock.Anything, "127.0.0.1").Once()
		r := newRig(t, func(c *githttp.Config) { c.Limiter = limiter })
		code, _, _ := r.do(t, "GET", path, "u", "wrong", nil, nil)
		assert.Equal(t, 401, code)
	})
	t.Run("a valid secret is not a failure", func(t *testing.T) {
		t.Parallel()
		limiter := mocks.NewFailureLimiter(t)
		limiter.EXPECT().Blocked(mock.Anything, "127.0.0.1").Return(false, time.Duration(0)).Once()
		r := newRig(t, func(c *githttp.Config) { c.Limiter = limiter })
		code, _, _ := r.do(t, "GET", path, "u", "root-secret", nil, nil)
		assert.Equal(t, 200, code)
	})
}

func TestTrafficUploadPack(t *testing.T) {
	for _, secret := range []string{"", "reader-secret"} {
		t.Run(secret, func(t *testing.T) {
			f := mocks.NewTrafficRecorder(t)
			f.EXPECT().Hit(mock.Anything, domain.TrafficClone, mock.Anything, mock.Anything, mock.Anything).Once()
			rig := newRig(t, func(c *githttp.Config) { c.Traffic = f })
			rig.do(t, "GET", "/pub/info/refs?service=git-upload-pack", "", secret, nil, nil)
			f.AssertNumberOfCalls(t, "Hit", 0)
			rig.do(t, "POST", "/pub/git-upload-pack", "", secret, strings.NewReader("0000"), nil)
			f.AssertNumberOfCalls(t, "Hit", 1)
			rig.do(t, "POST", "/missing/git-upload-pack", "", secret, strings.NewReader("0000"), nil)
			f.AssertNumberOfCalls(t, "Hit", 1)
		})
	}
}
