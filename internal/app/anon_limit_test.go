// SPDX-License-Identifier: AGPL-3.0-or-later

package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	pb "bnema.dev/ermite-api/gen/ermite"
	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/adapters/githttp"
	"bnema.dev/ermite/internal/adapters/httpserver"
	"bnema.dev/ermite/internal/adapters/rpc"
	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/config"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/ports"
	"bnema.dev/ermite/internal/ports/mocks"
)

// The limit of anonymous requests, wired like `ermite serve`: anonymous web
// and Git requests share one budget per client, every kind of valid
// credential is let through, a made-up one is not.
func TestAnonRateLimitThroughTheServer(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{
		config.EnvAnonRateLimit: "0.001", // no refill within the test
		config.EnvAnonRateBurst: "4",
	}})
	_, err := h.forge.Repos.Create(h.ctx, domain.Root(), ports.CreateRepoParams{Name: h.name("pub"), Visibility: domain.VisibilityPublic})
	require.NoError(t, err)
	stored := h.token([]domain.Scope{domain.ScopeRepoRead})
	link, err := h.forge.Sessions.CreateLoginLink(h.ctx, domain.Owner())
	require.NoError(t, err)
	u, err := url.Parse(link.URL)
	require.NoError(t, err)
	session, _, err := h.forge.Sessions.Login(h.ctx, strings.TrimPrefix(u.Path, "/-/login/"))
	require.NoError(t, err)

	bearer := func(tok string) http.Header { return http.Header{"Authorization": {"Bearer " + tok}} }
	fake := bearer(domain.TokenSecretPrefix + "made-up")

	// The burst: web pages, a clone's discovery, one with a made-up token.
	assert.Equal(t, http.StatusOK, h.status("GET", "/", nil))
	assert.Equal(t, http.StatusOK, h.status("GET", "/pub", nil))
	assert.Equal(t, http.StatusOK, h.status("GET", "/pub.git/info/refs?service=git-upload-pack", nil))
	assert.Equal(t, http.StatusOK, h.status("GET", "/", fake), "a made-up token on a public page reads as anonymous")
	assert.Equal(t, http.StatusTooManyRequests, h.status("GET", "/pub", nil))
	assert.Equal(t, http.StatusTooManyRequests, h.status("GET", "/pub.git/info/refs?service=git-upload-pack", nil))
	assert.Equal(t, http.StatusTooManyRequests, h.status("GET", "/pub", fake), "a made-up token is no way past")
	assert.Equal(t, http.StatusTooManyRequests, h.status("GET", "/pub", http.Header{"Cookie": {sessionCookie + "=forged"}}))

	// Valid credentials of every kind are not limited.
	assert.Equal(t, http.StatusOK, h.status("GET", "/pub", bearer(adminToken)), "admin token")
	assert.Equal(t, http.StatusOK, h.status("GET", "/pub", http.Header{"Cookie": {sessionCookie + "=" + session}}), "web session")
	req, err := http.NewRequest("GET", h.url("/pub.git/info/refs?service=git-upload-pack"), nil)
	require.NoError(t, err)
	req.SetBasicAuth("x", stored)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "git with a stored token")
	_, err = h.api(stored).repo.ListRepos(h.ctx, &pb.ListReposRequest{})
	assert.NoError(t, err, "the API with a stored token")
	assert.Equal(t, http.StatusOK, h.status("GET", "/-/github/api/repos/owner/pub", bearer(stored)))
	_, err = h.api("").repo.ListRepos(h.ctx, &pb.ListReposRequest{})
	// Connect reads a 429 without a Connect body as unavailable (retryable).
	assert.Equal(t, "unavailable", codeName(err), "an anonymous API call is limited")

	// Exempt paths.
	assert.Equal(t, http.StatusOK, h.status("GET", "/-/health", nil))
	assert.NotEqual(t, http.StatusTooManyRequests, h.status("GET", "/-/static/css/site.css", nil))
	assert.NotEqual(t, http.StatusTooManyRequests, h.status("GET", "/robots.txt", nil))

	assert.Contains(t, h.logs.String(), "anonymous requests over the rate limit refused")
}

func TestAnonRateLimitMachineCredentials(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{
		config.EnvAnonRateLimit: "0.001", config.EnvAnonRateBurst: "1", config.EnvSecretsKey: secretsKeyA,
	}})
	reg, err := h.api(adminToken).runner.RegisterRunner(h.ctx, &pb.RegisterRunnerRequest{
		Name: "r1", Labels: []string{"self-hosted"}, Version: "devel", Isolation: pb.RunnerIsolation_RUNNER_ISOLATION_VM, Arch: "x64", Os: "linux",
	})
	require.NoError(t, err)
	runner := reg.GetRunnerToken()

	_ = h.status("GET", "/", nil)
	_, err = h.api(runner).runner.FetchJob(h.ctx, &pb.FetchJobRequest{Version: strings.Repeat("x", 1000)})
	assert.Equal(t, "invalid_argument", codeName(err), "runner fetch is not anonymously limited")
	// Machine paths without bearer credentials consume the anonymous budget.
	assert.Equal(t, http.StatusTooManyRequests, h.status("GET", "/-/oidc/token", nil))
	_, err = h.api("").runner.Heartbeat(h.ctx, &pb.HeartbeatRequest{})
	assert.Equal(t, "unavailable", codeName(err))
}

// ERMITE_ANON_RATE_LIMIT=0 turns the limit off.
func TestAnonRateLimitOff(t *testing.T) {
	h := newHarness(t, harnessOpts{env: map[string]string{config.EnvAnonRateLimit: "0", config.EnvAnonRateBurst: "1"}})
	for range 10 {
		assert.Equal(t, http.StatusOK, h.status("GET", "/", nil))
	}
}

func TestAnonymousWatchCapSharedAcrossRPCAndSSE(t *testing.T) {
	h := newHarness(t, harnessOpts{trustedProxies: "127.0.0.0/8", env: map[string]string{
		config.EnvAnonWatchMax: "2", config.EnvAnonRateLimit: "0",
	}})
	ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
	defer cancel()
	anon := h.api("")
	stream, err := anon.event.Watch(ctx, &pb.WatchRequest{Topics: []string{"home"}})
	require.NoError(t, err)
	defer func() { _ = stream.Close() }()
	open := func() *http.Response {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.url("/-/events?topic=home"), nil)
		require.NoError(t, err)
		resp, err := h.srv.Client().Do(req)
		require.NoError(t, err)
		return resp
	}
	admitted := open()
	defer func() { _ = admitted.Body.Close() }()
	require.Equal(t, http.StatusOK, admitted.StatusCode)
	assert.Equal(t, "resource_exhausted", codeName(watchErr(ctx, anon, "home")))
	denied := open()
	defer func() { _ = denied.Body.Close() }()
	assert.Equal(t, http.StatusTooManyRequests, denied.StatusCode)
	assert.Equal(t, "10", denied.Header.Get("Retry-After"))
	assert.Equal(t, "no-store", denied.Header.Get("Cache-Control"))
}

func TestAnonExemptionBoundaries(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	heartbeat := httpserver.APIPrefix + ermiteconnect.RunnerServiceHeartbeatProcedure
	artifact := httpserver.APIPrefix + ermiteconnect.JobArtifactServiceListJobArtifactsProcedure
	bearer := "Bearer " + domain.JobTokenPrefix + strings.Repeat("a", domain.CITokenRandomLen)
	oidcBearer := "Bearer " + domain.OIDCRequestTokenPrefix + strings.Repeat("a", domain.CITokenRandomLen)
	for _, tc := range []struct {
		method, path, auth string
		exempt             bool
	}{
		{"GET", "/-/health", "", true},
		{"HEAD", "/robots.txt", "", true},
		{"GET", "/-/static/css/site.css", "", true},
		{"POST", "/-/health", "", false},
		{"POST", "/robots.txt", "", false},
		{"POST", "/-/static/site.css", "", false},
		{"GET", "/-/%68ealth", "", false},
		{"GET", "/x/../-/health", "", false},
		{"GET", "/./robots.txt", "", false},
		{"GET", "/-/static//site.css", "", false},
		{"GET", "/-/static/./site.css", "", false},
		{"GET", "/-/static/x/../site.css", "", false},
		{"GET", "/-/static/%2e%2E/site.css", "", false},
		{"GET", "/-/static/x%2Fy.css", "", false},
		{"GET", "/-/static%2fsite.css", "", false},
		{"POST", heartbeat, bearer, true},
		{"POST", heartbeat, "Bearer malformed", false},
		{"POST", heartbeat, oidcBearer, false},
		{"POST", artifact, bearer, true},
		{"GET", heartbeat, bearer, false},
		{"POST", heartbeat, "", false},
		{"POST", heartbeat, "Bearer ", false},
		{"POST", heartbeat, "token nope", false},
		{"POST", heartbeat + "/extra", bearer, false},
		{"POST", httpserver.APIPrefix + "/ermite.RunnerServiceLookalike/Heartbeat", bearer, false},
		{"POST", httpserver.APIPrefix + "/ermite.RunnerService/Unknown", bearer, false},
		{"POST", httpserver.APIPrefix + ermiteconnect.RunnerServiceRegisterRunnerProcedure, bearer, false},
		{"GET", "/-/oidc/token", oidcBearer, true},
		{"HEAD", "/-/oidc/token", oidcBearer, true},
		{"GET", "/-/oidc/token", "", false},
		{"POST", "/-/oidc/token", oidcBearer, false},
		{"GET", "/-/oidc/token/extra", bearer, false},
		{"GET", "/-/oidc/%74oken", bearer, false},
	} {
		t.Run(tc.method+" "+tc.path+" "+tc.auth, func(t *testing.T) {
			calls := 0
			target := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(http.StatusNoContent)
			})
			failures := clientlimit.NewLimiter(nil)
			srv := httpserver.New(httpserver.Config{
				API:    target,
				Routes: []httpserver.Route{{Pattern: "/", Handler: target}, {Pattern: "/-/static/", Handler: target}, {Pattern: "/-/oidc/", Handler: target}},
				AnonLimit: httpserver.AnonLimit{
					Limiter:     clientlimit.NewRateLimiter(0.001, 1, nil),
					Credentials: credentialChecker{auth: h.forge.Auth}, Failures: failures, Exempt: machineAuthPath,
				},
			}).Handler()
			send := func(method, path, auth string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, path, nil)
				r.Header.Set("Authorization", auth)
				w := httptest.NewRecorder()
				srv.ServeHTTP(w, r)
				return w
			}
			require.Equal(t, http.StatusNoContent, send("GET", "/", "").Code)
			calls = 0
			w := send(tc.method, tc.path, tc.auth)
			if tc.exempt {
				assert.NotEqual(t, http.StatusTooManyRequests, w.Code)
			} else {
				assert.Equal(t, http.StatusTooManyRequests, w.Code)
				assert.Zero(t, calls, "request must not reach the handler")
			}
		})
	}
}

func TestCredentialLookupOnce(t *testing.T) {
	auth := mocks.NewAuthService(t)
	auth.EXPECT().Authenticate(mock.Anything, "stored").Return(domain.Root(), nil).Twice()
	repos := mocks.NewRepoService(t)
	repos.EXPECT().ListPage(mock.Anything, domain.Root(), 0, "").Return(ports.RepoPage{}, nil).Once()
	name, err := domain.ParseRepoName("pub")
	require.NoError(t, err)
	repos.EXPECT().Get(mock.Anything, domain.Root(), name).Return(domain.Repo{}, domain.ErrNotFound).Once()
	repos.EXPECT().CurrentName(mock.Anything, domain.Root(), name).Return(domain.RepoName{}, domain.ErrNotFound).Once()
	failures := clientlimit.NewLimiter(nil)
	git := githttp.New(githttp.Config{Auth: auth, Repos: repos, Limiter: failures})
	api := rpc.New(rpc.Config{Auth: auth, Repos: repos, Limiter: failures})
	srv := httptest.NewServer(httpserver.New(httpserver.Config{
		Routes: []httpserver.Route{{Pattern: "/{repo}/info/refs", Handler: git}}, API: api.Handler(),
		AnonLimit: httpserver.AnonLimit{Credentials: credentialChecker{auth: auth}, Failures: failures},
	}).Handler())
	defer srv.Close()
	_, err = newClients(srv.URL+httpserver.APIPrefix, "stored").repo.ListRepos(t.Context(), &pb.ListReposRequest{})
	require.NoError(t, err)
	// The RPC has already completed, so twice total cannot mask duplicate RPC lookups.
	auth.AssertNumberOfCalls(t, "Authenticate", 1)
	req := httptest.NewRequest("GET", "/pub.git/info/refs?service=git-upload-pack", nil)
	req.SetBasicAuth("user", "stored")
	w := httptest.NewRecorder()
	srv.Config.Handler.ServeHTTP(w, req)
	assert.Equal(t, http.StatusNotFound, w.Code)
}

func TestJobRepositoryTokenClonesPastAnonymousRateLimit(t *testing.T) {
	c := newCIHarnessWith(t, harnessOpts{env: map[string]string{
		config.EnvAnonRateLimit: "0.001", config.EnvAnonRateBurst: "1",
	}}, nil)
	runner := c.registerRunner("alpha", "ubuntu-latest")
	job := c.startJob(runner)
	token := job.GetGithubToken()
	require.True(t, domain.IsRepoToken(token))
	const refs = "/proj.git/info/refs?service=git-upload-pack"
	// Spend the burst if the harness startup has not already done so.
	_ = c.status("GET", "/", nil)
	require.Equal(t, http.StatusTooManyRequests, c.status("GET", refs, nil))
	require.Equal(t, http.StatusOK, c.status("GET", refs, http.Header{"Authorization": {basic(token)}}))
	// The repository is nonempty: a shallow clone negotiates and fetches via upload-pack.
	out, err := c.clone(token, c.url("/proj.git"), "--depth", "1")
	require.NoError(t, err, out)
	require.Equal(t, http.StatusTooManyRequests, c.status("GET", refs, nil))
}
