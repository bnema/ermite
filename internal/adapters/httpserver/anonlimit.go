// SPDX-License-Identifier: AGPL-3.0-or-later

package httpserver

import (
	"math"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"bnema.dev/zerowrap"

	"bnema.dev/ermite/internal/clientlimit"
	"bnema.dev/ermite/internal/httpauth"
	"bnema.dev/ermite/internal/ports"
)

// AnonLimit limits the requests that carry no valid credential, per client
// address.
type AnonLimit struct {
	// Exempt identifies machine-only endpoints that enforce authentication themselves.
	Exempt func(method, escapedPath string) bool

	// Limiter counts the anonymous requests per client. Nil turns the limit
	// off.
	Limiter ports.RequestLimiter
	// Credentials checks the credential a request carries. A request whose
	// credential is valid is not limited; one whose credential is not valid
	// is anonymous. Required with Limiter.
	Credentials ports.CredentialChecker
	// Failures is the budget of failed authentications the handlers share.
	// A client that used it up is not checked (its requests are anonymous),
	// and a refused request with a credential that is not valid counts as a
	// failure, since no handler sees it. Required with Limiter.
	Failures ports.FailureLimiter
	// SessionCookie is the name of the web session cookie.
	SessionCookie string
	// TrustedProxies are the networks whose X-Forwarded-For names the client.
	TrustedProxies []netip.Prefix
}

// anonExemptPaths are never limited: the health check, and what a crawler is
// told to read first.
var anonExemptPaths = map[string]bool{
	"/-/health":   true,
	"/robots.txt": true,
}

// anonExemptPrefix holds the static assets of the web: a page needs them,
// and they are cached.
const anonExemptPrefix = "/-/static/"

// anonExempt checks the wire path before ServeMux can redirect or decode it.
func anonExempt(r *http.Request, machine func(method, escapedPath string) bool) bool {
	p := r.URL.EscapedPath()
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		if anonExemptPaths[p] {
			return true
		}
		if strings.HasPrefix(p, anonExemptPrefix) {
			return unambiguousStaticPath(p)
		}
	}
	if machine == nil || !machine(r.Method, p) {
		return false
	}
	scheme, secret, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	return ok && strings.EqualFold(scheme, "Bearer") && strings.TrimSpace(secret) != ""
}

// Exact route matches cannot contain ambiguous segments. The static prefix
// also needs to check the remainder, without decoding it or cleaning the path.
func unambiguousStaticPath(p string) bool {
	if strings.Contains(p, "//") || strings.Contains(p, "/./") || strings.Contains(p, "/../") ||
		strings.HasSuffix(p, "/.") || strings.HasSuffix(p, "/..") {
		return false
	}
	for i := 0; i+2 < len(p); i++ {
		if p[i] == '%' && p[i+1] == '2' && (p[i+2] == 'e' || p[i+2] == 'E' || p[i+2] == 'f' || p[i+2] == 'F') {
			return false
		}
	}
	return true
}

// withAnonLimit refuses with 429 the requests of a client that has used up
// its budget of anonymous requests. A request with a valid credential (an
// Authorization header with a valid token, or a valid session cookie) is not
// counted. A credential that is not valid, or that cannot be checked, counts
// as none: adding a made-up header does not get past the limit. The
// handlers still authenticate the request themselves and count failures.
// Checking a token costs a store lookup, so a client out of failed
// authentications is not checked at all.
//
// Refused requests are logged at most once a minute per client, with their
// number.
func withAnonLimit(next http.Handler, cfg AnonLimit) http.Handler {
	if cfg.Limiter == nil || cfg.Credentials == nil || cfg.Failures == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if anonExempt(r, cfg.Exempt) {
			next.ServeHTTP(w, r)
			return
		}
		ctx := r.Context()
		addr := clientlimit.ClientAddr(r, cfg.TrustedProxies)
		ok, badToken := authenticated(r, addr, cfg)
		if ok {
			next.ServeHTTP(w, r)
			return
		}
		d := cfg.Limiter.Allow(ctx, addr)
		if d.Allowed {
			next.ServeHTTP(w, r)
			return
		}
		if badToken {
			cfg.Failures.Fail(ctx, addr)
		}
		if d.Refused > 0 {
			log := zerowrap.FromCtx(ctx)
			log.Warn().Str("client", d.Key).Int("refused", d.Refused).Msg("anonymous requests over the rate limit refused")
		}
		h := w.Header()
		h.Set("Retry-After", strconv.Itoa(int(math.Ceil(d.RetryAfter.Seconds()))))
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("too many requests: sign in or retry later\n"))
	})
}

// authenticated reports whether the request carries a valid credential, and
// whether it carries a token that is not valid. It fails closed: a check that
// cannot be made is no credential, and a client blocked for failed
// authentications has its tokens refused unchecked.
func authenticated(r *http.Request, addr string, cfg AnonLimit) (ok, badToken bool) {
	ctx := r.Context()
	if secret, present := httpauth.Credentials(r); present {
		if blocked, _ := cfg.Failures.Blocked(ctx, addr); !blocked {
			valid, err := cfg.Credentials.ValidToken(ctx, secret)
			switch {
			case err != nil:
				log := zerowrap.FromCtx(ctx)
				log.Debug().Err(err).Msg("check request credential for the anonymous limit")
			case valid:
				return true, false
			default:
				badToken = true
			}
		}
	}
	if cfg.SessionCookie != "" {
		if c, err := r.Cookie(cfg.SessionCookie); err == nil && c.Value != "" {
			valid, err := cfg.Credentials.ValidSession(ctx, c.Value)
			if err != nil {
				log := zerowrap.FromCtx(ctx)
				log.Debug().Err(err).Msg("check web session for the anonymous limit")
			}
			if valid {
				return true, false
			}
		}
	}
	return false, badToken
}
