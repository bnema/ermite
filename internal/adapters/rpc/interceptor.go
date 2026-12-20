// SPDX-License-Identifier: AGPL-3.0-or-later

package rpc

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"bnema.dev/zerowrap"
	"connectrpc.com/connect/v2"

	"bnema.dev/ermite-api/gen/ermite/ermiteconnect"
	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/domain"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
)

// interceptor authenticates the caller of every call and logs it.
//
// A request that carries "Authorization: Bearer <secret>" is authenticated
// with it; one without the header is anonymous. A secret that is not valid is
// unauthenticated and counts as a failure of the client address in the
// limiter; a client that used up its failures gets resource_exhausted (429 on
// the Connect protocol) whatever it presents, like on the Git routes.
//
// A principal in the context of a network request, say one put there by a
// server's base context, is ignored and the request is authenticated from its
// headers.
type interceptor struct {
	auth    ports.AuthService
	limiter ports.FailureLimiter
	trusted []netip.Prefix
}

func newInterceptor(cfg Config) *interceptor {
	return &interceptor{auth: cfg.Auth, limiter: cfg.Limiter, trusted: cfg.TrustedProxies}
}

// authenticate returns the context to run the call in.
func (i *interceptor) authenticate(ctx context.Context, procedure, peerAddr string, h http.Header) (context.Context, error) {
	// Whatever the context carried, the caller is anonymous until proven
	// otherwise.
	ctx = domain.ContextWithPrincipal(ctx, domain.Anonymous())
	if procedure == ermiteconnect.ServerServiceGetVersionProcedure || procedure == ermiteconnect.ServerServiceGetSigningKeyProcedure {
		// GetVersion needs no authentication, so that a client can check
		// compatibility first, even with a token that has expired. The signing
		// key is public: whoever verifies a commit needs it.
		return ctx, nil
	}
	log := zerowrap.FromCtx(ctx)
	addr := clientlimit.ClientAddr(&http.Request{RemoteAddr: peerAddr, Header: h}, i.trusted)
	ctx = context.WithValue(ctx, clientKey{}, clientlimit.Key(addr))
	if blocked, wait := httpauth.Blocked(ctx, addr, i.limiter.Blocked); blocked {
		log.Warn().Str("client", addr).Msg("too many failed authentications, api request blocked")
		err := connect.NewError(connect.CodeResourceExhausted, "too many failed authentications")
		if info, ok := connect.CallInfoForServerContext(ctx); ok {
			info.ResponseHeader().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		}
		return ctx, err
	}

	secret, present := bearer(h)
	if !present {
		return ctx, nil
	}
	if UsesRunnerSecret(procedure) {
		// A runner or job token: not a stored token. The use case checks it
		// and answers unauthenticated; runnerService.failed counts the
		// failures against the client address.
		ctx = context.WithValue(ctx, addrKey{}, addr)
		return context.WithValue(ctx, secretKey{}, secret), nil
	}
	p, err := httpauth.Resolve(ctx, httpauth.Token, secret, i.auth.Authenticate)
	switch {
	case errors.Is(err, domain.ErrUnauthenticated):
		httpauth.RecordFailure(ctx, func() { i.limiter.Fail(ctx, addr) })
		log.Debug().Str("client", addr).Msg("invalid api credentials")
		return ctx, connect.NewError(connect.CodeUnauthenticated, "invalid token")
	case err != nil:
		return ctx, connectError(ctx, err)
	}
	return domain.ContextWithPrincipal(ctx, p), nil
}

type clientKey struct{}

// addrKey carries the normalized client address of a call whose credential the
// use case checks.
type addrKey struct{}

func addrFromContext(ctx context.Context) string {
	a, _ := ctx.Value(addrKey{}).(string)
	return a
}

// clientFromContext returns the normalized address of the client of a call:
// its peer, empty when there is none.
func clientFromContext(ctx context.Context) string {
	c, _ := ctx.Value(clientKey{}).(string)
	return c
}

// bearer extracts the secret of an "Authorization: Bearer" header. present is
// true when the header exists, even when it carries nothing usable, which
// then fails authentication.
func bearer(h http.Header) (secret string, present bool) {
	auth := h.Get("Authorization")
	if auth == "" {
		return "", false
	}
	scheme, rest, ok := strings.Cut(auth, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", true
	}
	return strings.TrimSpace(rest), true
}

// logCall logs a finished call at debug level: code, caller and duration, with
// the procedure and repository of the call (callLog). Never headers or
// messages: they can carry credentials.
func logCall(ctx context.Context, start time.Time, err error) {
	code := "ok"
	if err != nil {
		code = connect.CodeOf(err).String()
	}
	p, _ := domain.PrincipalFromContext(ctx)
	log := callLog(ctx)
	log.Debug().
		Str("code", code).
		Str("principal", p.Label()).Str("token_id", p.TokenID()).
		Dur("duration", time.Since(start)).
		Msg("api call")
}

func (i *interceptor) intercept(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (err error) {
		start := time.Now()
		ctx, stream = withCallLog(ctx, spec, stream)
		info, _ := connect.CallInfoForServerContext(ctx)
		h := make(http.Header)
		for k, v := range info.RequestHeader().All() {
			h[k] = v
		}
		ctx, err = i.authenticate(ctx, spec.Procedure, info.PeerAddr, h)
		if err == nil {
			err = next(ctx, spec, stream)
		}
		logCall(ctx, start, err)
		return err
	}
}

// withCallLog gives the call a logger of its own that names its procedure, so
// that whatever the call logs, the lines of the use cases included, says which
// call it was. For a call with one request message (unary or server stream),
// the returned stream records the repository of that message when it has one:
// the field repo, a valid repository name, never anything else of the
// message.
//
// The repository is not put on the shared logger: the use cases name it on
// their own lines, which the web and Git routes log too. Only the lines of
// this package add it, through callLog, so that every line has one repo.
func withCallLog(ctx context.Context, spec connect.Spec, stream connect.ServerStream) (context.Context, connect.ServerStream) {
	ctx = zerowrap.CtxWithField(ctx, "procedure", spec.Procedure)
	if stream == nil || spec.StreamType&connect.StreamTypeClient != 0 {
		return ctx, stream // several request messages: no one repository
	}
	rs := &repoLogStream{ServerStream: stream}
	return context.WithValue(ctx, callRepoKey{}, rs), rs
}

type callRepoKey struct{}

// callLog returns the logger of the call with the repository of its request,
// for the lines this package logs.
func callLog(ctx context.Context) zerowrap.Logger {
	log := zerowrap.FromCtx(ctx)
	if rs, ok := ctx.Value(callRepoKey{}).(*repoLogStream); ok && rs.repo != "" {
		return zerowrap.Logger{Logger: log.With().Str("repo", rs.repo).Logger()}
	}
	return log
}

// repoLogStream records the repository of the request when it is received.
// The generated handlers receive the request before they run the method, in
// the goroutine of the call, so nothing reads it concurrently.
type repoLogStream struct {
	connect.ServerStream
	repo     string
	received bool
}

// repoRequest is a request message about a repository: most of the API.
type repoRequest interface{ GetRepo() string }

func (s *repoLogStream) Receive(msg any) error {
	err := s.ServerStream.Receive(msg)
	if err != nil || s.received {
		return err
	}
	s.received = true
	if r, ok := msg.(repoRequest); ok {
		if name, perr := domain.ParseRepoName(r.GetRepo()); perr == nil {
			s.repo = name.String()
		}
	}
	return nil
}
