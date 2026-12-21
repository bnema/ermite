// SPDX-License-Identifier: AGPL-3.0-or-later

// Package githttp serves Git over smart HTTP: it routes, authenticates and
// authorizes a request, then lets `git http-backend` answer it through
// net/http/cgi. It also hosts the Unix-socket server that the push hooks call
// back into.
package githttp

import (
	"cmp"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/cgi"
	"net/netip"
	"net/url"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
)

// Patterns are the ServeMux patterns the handler serves. Everything else
// under /<name>/ (dumb HTTP, HEAD, objects/...) is a 404 from the mux.
var Patterns = []string{
	"GET /{repo}/info/refs",
	"POST /{repo}/git-upload-pack",
	"POST /{repo}/git-receive-pack",
}

// OwnerPatterns are the patterns of Patterns under /<owner>/, where owner is
// ERMITE_OWNER: the URL github.repository gives (actions/checkout clones
// <server_url>/<owner>/<repo>, with no .git suffix). The owner is a literal
// segment so that the patterns never overlap the /-/ routes, and other owners
// fall through to the web, which answers 404. The handler matches the owner
// without regard to case, as GitHub does, but the mux only the exact spelling
// of ERMITE_OWNER (lower case, like a repository name); register them only for
// a valid owner and set Config.Owner to the same.
func OwnerPatterns(owner string) []string {
	out := make([]string, len(Patterns))
	for i, p := range Patterns {
		method, path, _ := strings.Cut(p, " ")
		out[i] = method + " /" + owner + path
	}
	return out
}

// DefaultMaxBodyBytes bounds a request body (a push) when Config.MaxBodyBytes
// is zero.
const DefaultMaxBodyBytes int64 = 4 << 30

// uploadPackMaxBody bounds the body of git-upload-pack, which is only a list
// of wants and haves: git http-backend buffers it whole when its length is
// unknown, so it must stay small whatever Config.MaxBodyBytes says.
const uploadPackMaxBody int64 = 64 << 20

// Names of the environment variables that carry the hook callback settings
// from ermite, through git, to the hook process.
const (
	// EnvHookSocket is the path of the hook Unix socket.
	EnvHookSocket = "ERMITE_HOOK_SOCKET"
	// EnvHookToken is the per-request hook token.
	EnvHookToken = "ERMITE_HOOK_TOKEN"
)

const (
	serviceUpload  = "git-upload-pack"
	serviceReceive = "git-receive-pack"
)

// Config configures a Handler.
type Config struct {
	// Traffic collects admitted clones without blocking; nil disables collection.
	Traffic ports.TrafficRecorder
	Auth    ports.AuthService
	Repos   ports.RepoLookup
	Pushes  ports.PushService
	Backend ports.GitBackend
	// Owner is ERMITE_OWNER: /<owner>/<repo>/... is served like /<repo>/...
	// (see OwnerPatterns). Empty serves the second form nowhere.
	Owner string
	// Hooks provides hook tokens for pushes. It is required.
	Hooks ports.HookTokens
	// TrustedProxies are the networks allowed to set X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// Limiter counts failed authentications; nil builds a default one.
	Limiter ports.FailureLimiter
	// MaxBodyBytes bounds the body of a push; 0 means DefaultMaxBodyBytes.
	// The body of a fetch is bounded by 64 MiB at most.
	MaxBodyBytes int64
	// MaxUploadPacks bounds the git-upload-pack backends (fetches, clones,
	// and the ref advertisement that precedes them) running at once; 0 means
	// 2*GOMAXPROCS.
	MaxUploadPacks int
	// MaxReceivePacks bounds the git-receive-pack backends (pushes) running
	// at once; 0 means max(2, GOMAXPROCS/2).
	MaxReceivePacks int
	// MaxPerClient bounds the backends running at once for one client (see
	// clientlimit.Key); 0 means DefaultMaxPerClient.
	MaxPerClient int
}

// Bounds on the git http-backend processes and on how long a client may take
// to send a request body.
const (
	// DefaultMaxPerClient is the backends one client may run at once.
	DefaultMaxPerClient = 4

	// retryAfter is the Retry-After, in seconds, of a request refused because
	// the backends are busy.
	retryAfter = "5"

	// fetchBodyTimeout is the whole time a client has to send the body of a
	// fetch, which is small (64 MiB at most).
	fetchBodyTimeout = 60 * time.Second
	// pushIdleTimeout is how long a push may go without sending a byte. A
	// push is bounded by its size, not by its duration, so the deadline moves
	// forward with every read.
	pushIdleTimeout = 2 * time.Minute
)

// Handler serves the smart HTTP routes of Patterns.
type Handler struct {
	cfg             Config
	limiter         ports.FailureLimiter
	maxBody         int64
	clientRefusals  *refusalLog
	serviceRefusals *refusalLog

	upload, receive chan struct{} // slots of the backends, per service

	mu      sync.Mutex     // guards clients
	clients map[string]int // backends running, per clientlimit.Key
	perCli  int
}

// New builds a Handler.
func New(cfg Config) *Handler {
	h := &Handler{cfg: cfg, limiter: cfg.Limiter, maxBody: cfg.MaxBodyBytes}
	if h.limiter == nil {
		h.limiter = clientlimit.NewLimiter(nil)
	}
	if h.maxBody <= 0 {
		h.maxBody = DefaultMaxBodyBytes
	}
	procs := runtime.GOMAXPROCS(0)
	h.upload = make(chan struct{}, cmp.Or(cfg.MaxUploadPacks, 2*procs))
	h.receive = make(chan struct{}, cmp.Or(cfg.MaxReceivePacks, max(2, procs/2)))
	h.perCli = cmp.Or(cfg.MaxPerClient, DefaultMaxPerClient)
	h.clients = make(map[string]int)
	h.clientRefusals = &refusalLog{now: time.Now, interval: refusalLogInterval, seen: make(map[string]*refusalEntry)}
	h.serviceRefusals = &refusalLog{now: time.Now, interval: refusalLogInterval, seen: make(map[string]*refusalEntry)}
	return h
}

// route is a parsed Git request.
type route struct {
	repo    string // the path segment, with any .git suffix
	suffix  string // "info/refs", "git-upload-pack" or "git-receive-pack"
	service string // serviceUpload or serviceReceive
}

func (rt route) push() bool { return rt.service == serviceReceive }

// gitSuffixes are the ends of the paths the handler serves, after the
// repository.
var gitSuffixes = []string{"/info/refs", "/" + serviceUpload, "/" + serviceReceive}

// parseRoute recognizes /<repo>/info/refs?service=..., /<repo>/git-upload-pack
// and /<repo>/git-receive-pack, and the same under /<owner>/ for the owner of
// the forge. info/refs without a service is the dumb protocol, which ermite
// does not serve.
//
//hexcheck:ignore suspicious-business-logic-in-adapter decodes smart-HTTP repository routes and owner aliases, validating methods and service query parameters
func (h *Handler) parseRoute(r *http.Request) (route, int) {
	p := strings.TrimPrefix(r.URL.Path, "/")
	var head, rest string
	for _, suffix := range gitSuffixes {
		if trimmed, ok := strings.CutSuffix(p, suffix); ok {
			head, rest = trimmed, suffix[1:]
			break
		}
	}
	if rest == "" {
		return route{}, http.StatusNotFound
	}
	seg := head
	if owner, repo, ok := strings.Cut(head, "/"); ok {
		// The owner is matched as GitHub does, without regard to case, like the
		// REST subset and the references of actions (domain.OwnerMatches).
		if !domain.OwnerMatches(h.cfg.Owner, owner) {
			return route{}, http.StatusNotFound
		}
		seg = repo
	}
	if seg == "" || strings.Contains(seg, "/") {
		return route{}, http.StatusNotFound
	}
	rt := route{repo: seg, suffix: rest}
	switch rest {
	case "info/refs":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return route{}, http.StatusMethodNotAllowed
		}
		// Exactly one service value: a repeated parameter is ambiguous, and
		// what is handed to the backend is rebuilt from this one anyway.
		switch svcs := r.URL.Query()["service"]; {
		case len(svcs) != 1:
			return route{}, http.StatusNotFound
		case svcs[0] == serviceUpload, svcs[0] == serviceReceive:
			rt.service = svcs[0]
		default:
			return route{}, http.StatusNotFound
		}
	case serviceUpload, serviceReceive:
		if r.Method != http.MethodPost {
			return route{}, http.StatusMethodNotAllowed
		}
		rt.service = rest
	}
	return rt, 0
}

// ServeHTTP implements http.Handler.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var rt route
	var name domain.RepoName
	var principal domain.Principal
	defer func() {
		log := zerowrap.FromCtx(r.Context())
		log.Debug().
			Str("repo", name.String()).
			Str("service", rt.service).
			Str("principal", principal.Label()).
			Str("token_id", principal.TokenID()).
			Msg("git request")
	}()

	rt, status := h.parseRoute(r)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	name, err := domain.ParseRepoPath(rt.repo)
	if err != nil {
		notFound(w)
		return
	}

	ctx := r.Context()
	log := zerowrap.FromCtx(ctx)
	addr := clientlimit.ClientAddr(r, h.cfg.TrustedProxies)
	if blocked, wait := httpauth.Blocked(ctx, addr, h.limiter.Blocked); blocked {
		log.Warn().Str("client", addr).Msg("too many failed authentications, request blocked")
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		http.Error(w, "too many failed authentications", http.StatusTooManyRequests)
		return
	}

	principal, err = h.authenticate(r, addr)
	if err != nil {
		if errors.Is(err, domain.ErrUnauthenticated) {
			challenge(w)
			return
		}
		log.Error().Err(err).Msg("authenticate git request")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	var repoID domain.RepoID
	if rt.push() {
		// Only the first request of a push may create the repository.
		repoID, err = h.cfg.Pushes.Open(ctx, principal, name, rt.suffix == "info/refs")
	} else {
		var repo domain.Repo
		repo, err = h.cfg.Repos.Get(ctx, principal, name)
		repoID = repo.ID
	}
	if err != nil {
		if errors.Is(err, domain.ErrNotFound) && h.redirectFormer(w, r, rt, name, principal) {
			return
		}
		h.denied(ctx, w, principal, err)
		return
	}

	h.serveBackend(w, r, rt, name, repoID, principal, clientlimit.Key(addr))
}

// redirectFormer answers 307 Temporary Redirect when name is a former name
// of a repository the principal may read: to the same URL with the current
// name, the /<owner>/ form, a .git suffix and the query kept, never cached.
// The fetches and the ref advertisement of a push redirect; the pack of a
// push (git-receive-pack) does not, as git follows only the first request of
// a command. It reports whether it answered, which a failure to tell does
// with 500.
func (h *Handler) redirectFormer(w http.ResponseWriter, r *http.Request, rt route, name domain.RepoName, p domain.Principal) bool {
	if rt.suffix == serviceReceive {
		return false
	}
	ctx := r.Context()
	current, err := h.cfg.Repos.CurrentName(ctx, p, name)
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return false
	case err != nil:
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Str("repo", name.String()).Msg("resolve former repository name")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return true
	}
	w.Header().Set("Location", formerLocation(r, rt, current))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusTemporaryRedirect)
	return true
}

// formerLocation is the path and query of r with the repository segment of rt
// replaced by current, keeping its .git suffix.
func formerLocation(r *http.Request, rt route, current domain.RepoName) string {
	head := strings.TrimSuffix(strings.TrimSuffix(r.URL.Path, "/"+rt.suffix), rt.repo)
	seg := current.String()
	if strings.HasSuffix(rt.repo, ".git") {
		seg += ".git"
	}
	u := url.URL{Path: head + seg + "/" + rt.suffix, RawQuery: r.URL.RawQuery}
	return u.String()
}

// authenticate reads the credentials of the request. No credentials is the
// anonymous principal; credentials that are not valid count as a failure of
// the client address and give domain.ErrUnauthenticated.
func (h *Handler) authenticate(r *http.Request, addr string) (domain.Principal, error) {
	secret, present := credentials(r)
	if !present {
		return domain.Anonymous(), nil
	}
	p, err := httpauth.Resolve(r.Context(), httpauth.Token, secret, h.cfg.Auth.Authenticate)
	if err != nil {
		if errors.Is(err, domain.ErrUnauthenticated) {
			httpauth.RecordFailure(r.Context(), func() { h.limiter.Fail(r.Context(), addr) })
			log := zerowrap.FromCtx(r.Context())
			log.Debug().Str("client", addr).Msg("invalid credentials")
		}
		return domain.Anonymous(), err
	}
	return p, nil
}

// credentials extracts the token from an Authorization header: the password of
// Basic (the username is ignored, actions/checkout sends x-access-token), or
// the value of "Bearer" or "token". present is true when the
// header exists, even if it carries nothing usable, which then fails
// authentication.
func credentials(r *http.Request) (string, bool) { return httpauth.Credentials(r) }

// denied answers an authorization failure. A caller without valid
// credentials is asked for them wherever the repository does not show itself,
// which keeps a private repository and a missing one indistinguishable.
//
//hexcheck:ignore suspicious-business-logic-in-adapter implements the smart-HTTP protocol visibility/auth challenge policy (401 vs 404) for hidden or missing repositories
func (h *Handler) denied(ctx context.Context, w http.ResponseWriter, p domain.Principal, err error) {
	switch {
	case errors.Is(err, domain.ErrUnauthenticated):
		challenge(w)
	case errors.Is(err, domain.ErrNotFound):
		if p.IsAnonymous() {
			challenge(w)
			return
		}
		notFound(w)
	case errors.Is(err, domain.ErrForbidden):
		http.Error(w, "forbidden", http.StatusForbidden)
	default:
		log := zerowrap.FromCtx(ctx)
		log.Error().Err(err).Msg("authorize git request")
		http.Error(w, "internal error", http.StatusInternalServerError)
	}
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="ermite"`)
	http.Error(w, "authentication required", http.StatusUnauthorized)
}

func notFound(w http.ResponseWriter) { http.Error(w, "not found", http.StatusNotFound) }

// gitProtocolRe is what the Git-Protocol header may carry: colon-separated
// key=value pairs such as "version=2". Git passes it on as GIT_PROTOCOL to
// its subprocesses, so anything else is dropped.
var gitProtocolRe = regexp.MustCompile(`^[a-z0-9._-]+=[a-z0-9._-]+(:[a-z0-9._-]+=[a-z0-9._-]+)*$`)

// maxGitProtocolLen bounds the Git-Protocol header.
const maxGitProtocolLen = 128

// inheritedEnv are the variables net/http/cgi copies from the ermite process
// on some platforms (osDefaultInheritEnv). Setting them empty keeps the
// environment of the process out of Git and its hooks.
var inheritedEnv = []string{
	"LD_LIBRARY_PATH=", "LD_LIBRARYN32_PATH=", "LD_LIBRARY64_PATH=",
	"LD_LIBRARY_PATH_32=", "LD_LIBRARY_PATH_64=", "DYLD_LIBRARY_PATH=", "SHLIB_PATH=",
}

// acquire takes a backend slot for the client and the service of rt, or
// answers 429 (the client already runs its share) or 503 (the server runs all
// it can) with a Retry-After and reports false.
//
// It never waits. A backend can run for minutes, so a queue would only trade
// a refusal for a held connection and goroutine, and let a burst of requests
// pile up behind slow clones. Git does not retry by itself, but the refusal is
// cheap and says when to come back. release must be called when ok.
func (h *Handler) acquire(ctx context.Context, w http.ResponseWriter, rt route, client string) (release func(), ok bool) {
	logger := zerowrap.FromCtx(ctx)
	refuse := func(status int, msg string) {
		w.Header().Set("Retry-After", retryAfter)
		http.Error(w, msg, status)
	}

	h.mu.Lock()
	if h.clients[client] >= h.perCli {
		h.mu.Unlock()
		if ok, n := h.clientRefusals.allow(client); ok {
			logger.Warn().Str("client", client).Int("refused_since_last_log", n).Msg("too many git requests in progress for the client")
		}
		refuse(http.StatusTooManyRequests, "too many requests in progress")
		return nil, false
	}
	h.clients[client]++
	h.mu.Unlock()
	releaseClient := func() {
		h.mu.Lock()
		if h.clients[client]--; h.clients[client] <= 0 {
			delete(h.clients, client)
		}
		h.mu.Unlock()
	}

	slots := h.upload
	if rt.push() {
		slots = h.receive
	}
	select {
	case slots <- struct{}{}:
		return func() { <-slots; releaseClient() }, true
	default:
		releaseClient()
		if ok, n := h.serviceRefusals.allow(rt.service); ok {
			logger.Warn().Str("service", rt.service).Int("refused_since_last_log", n).Msg("all git backends busy, request refused")
		}
		refuse(http.StatusServiceUnavailable, "server busy")
		return nil, false
	}
}

// serveBackend runs git http-backend for an authorized request on the
// repository of ID id; name is for the logs and the traffic. A repository
// whose ID or directory has gone meanwhile answers 404.
func (h *Handler) serveBackend(w http.ResponseWriter, r *http.Request, rt route, name domain.RepoName, id domain.RepoID, p domain.Principal, client string) {
	ctx := r.Context()
	logger := zerowrap.FromCtx(ctx)

	release, ok := h.acquire(ctx, w, rt, client)
	if !ok {
		return
	}
	defer release()

	be, err := h.cfg.Backend.HTTPBackend(ctx, id, rt.push())
	if errors.Is(err, domain.ErrNotFound) {
		notFound(w)
		return
	}
	if err != nil {
		logger.Error().Err(err).Msg("prepare git http-backend")
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	env := append(append([]string(nil), be.Env...), inheritedEnv...)
	if rt.suffix == serviceReceive {
		token, revoke := h.cfg.Hooks.Register(ctx, name, id, p)
		defer revoke()
		env = append(env, EnvHookSocket+"="+h.cfg.Hooks.Socket(), EnvHookToken+"="+token)
	}

	req, status := h.backendRequest(w, r, rt, be.RepoPath)
	if status != 0 {
		http.Error(w, http.StatusText(status), status)
		return
	}
	defer func() { _ = req.Body.Close() }()

	if h.cfg.Traffic != nil && rt.suffix == serviceUpload {
		ip, _ := netip.ParseAddr(clientlimit.ClientAddr(r, h.cfg.TrustedProxies))
		h.cfg.Traffic.Hit(name, domain.TrafficClone, ip, r.UserAgent(), r.Referer())
	}

	(&cgi.Handler{
		Path:   be.Path,
		Dir:    be.Dir,
		Env:    env,
		Stderr: logWriter{ctx: ctx, repo: name.String()},
		Logger: log.New(logWriter{ctx: ctx, repo: name.String(), warn: true}, "", 0),
	}).ServeHTTP(w, req)
}

// bodyLimit is the largest request body accepted for the route.
func (h *Handler) bodyLimit(rt route) int64 {
	if rt.push() {
		return h.maxBody
	}
	return min(h.maxBody, uploadPackMaxBody)
}

// backendRequest builds the request handed to CGI. The path is the
// directory of the repository given by the backend (repoPath, relative to
// GIT_PROJECT_ROOT) followed by the service, the query is rebuilt from the validated
// service, and the headers are rebuilt from an allowlist: CGI turns every
// header into an environment variable of Git and of its hooks, so nothing
// else (credentials, cookies, forwarding headers, anything arbitrary) goes
// through. The body is streamed and cut off at the limit; a body of unknown
// length (chunked, which CGI refuses) is passed on with its length unknown.
// status is non-zero when the request must be refused.
func (h *Handler) backendRequest(w http.ResponseWriter, r *http.Request, rt route, repoPath string) (req *http.Request, status int) {
	limit := h.bodyLimit(rt)
	if r.ContentLength > limit {
		return nil, http.StatusRequestEntityTooLarge
	}
	req = r.Clone(r.Context())
	req.URL.Path = "/" + repoPath + "/" + rt.suffix
	req.URL.RawPath = ""
	req.URL.RawQuery = ""
	if rt.suffix == "info/refs" {
		req.URL.RawQuery = "service=" + rt.service
	}

	req.Header = make(http.Header, 5)
	for _, k := range []string{"Content-Type", "Accept", "User-Agent"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	if v := r.Header.Get("Git-Protocol"); v != "" && len(v) <= maxGitProtocolLen && gitProtocolRe.MatchString(v) {
		req.Header.Set("Git-Protocol", v)
	}

	var enc string
	if vals := r.Header.Values("Content-Encoding"); len(vals) > 0 {
		if len(vals) > 1 {
			return nil, http.StatusUnsupportedMediaType
		}
		enc = strings.ToLower(strings.TrimSpace(vals[0]))
		if strings.Contains(enc, ",") {
			return nil, http.StatusUnsupportedMediaType
		}
	}

	body := &deadlineBody{
		ReadCloser: http.MaxBytesReader(w, r.Body, limit),
		rc:         http.NewResponseController(w),
	}
	if rt.push() {
		body.idle = pushIdleTimeout
	} else {
		body.until = time.Now().Add(fetchBodyTimeout)
	}

	switch enc {
	case "", "identity":
		req.Body = body
		if r.ContentLength < 0 || len(r.TransferEncoding) > 0 {
			req.ContentLength = -1
			req.TransferEncoding = nil
		}
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, http.StatusRequestEntityTooLarge
			}
			return nil, http.StatusBadRequest
		}
		req.Body = http.MaxBytesReader(w, &gzipBody{gz: gz, under: body}, limit)
		req.ContentLength = -1
		req.TransferEncoding = nil
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	return req, 0
}

// gzipBody closes both the gzip reader and the underlying bounded body.
type gzipBody struct {
	gz    *gzip.Reader
	under io.Closer
}

func (g *gzipBody) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipBody) Close() error {
	err1 := g.gz.Close()
	err2 := g.under.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

// deadlineBody bounds the time a client takes to send a request body, which
// the server's own timeouts leave unbounded: a client that stalls would hold a
// backend slot and its process forever. Until the body ends, the connection
// read deadline is until, or when that is zero, idle after the last read. At
// the end of the body the deadline is lifted again, so that it does not cut
// the connection while the response is still being written.
type deadlineBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	idle  time.Duration // moves the deadline forward at each read, if non-zero
	until time.Time     // fixed deadline, when idle is zero
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	d := b.until
	if b.idle > 0 {
		d = time.Now().Add(b.idle)
	}
	// Not every ResponseWriter can set a deadline (HTTP/2 can, wrappers
	// might not): then the body is simply not bounded here.
	_ = b.rc.SetReadDeadline(d)
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// logWriter sends what the Git process (or the CGI layer) writes to its
// standard error to the logger of the request.
type logWriter struct {
	ctx  context.Context
	repo string
	warn bool
}

func (l logWriter) Write(b []byte) (int, error) {
	msg := strings.TrimSpace(string(b))
	if msg == "" {
		return len(b), nil
	}
	logger := zerowrap.FromCtx(l.ctx)
	if l.warn {
		logger.Warn().Str("repo", l.repo).Msg(msg)
	} else {
		logger.Debug().Str("repo", l.repo).Str("source", "git").Msg(msg)
	}
	return len(b), nil
}
