// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	MirrorMinInterval     = 5 * time.Minute  // densest cron allowed
	MirrorManualInterval  = 60 * time.Second // min gap between manual syncs (not --force)
	MirrorRepoPlaceholder = "{repo}"
)

// MirrorGlobalConfig is the server-wide mirror policy.
type MirrorGlobalConfig struct {
	Enabled     bool
	URLTemplate string // ssh URL containing MirrorRepoPlaceholder; "" allowed while disabled
	Cron        string // 5-field cron, UTC; "" allowed while disabled
	AllBranches bool
	UpdatedAt   time.Time
}

// MirrorRepoConfig is the per-repository entry: an override (URL != "") or an exclusion.
type MirrorRepoConfig struct {
	Repo        RepoName
	URL         string // "" means no override
	Cron        string // "" means inherit global cron
	AllBranches *bool  // nil means inherit
	Excluded    bool   // opt out of the global template; ignored when URL != ""
	UpdatedAt   time.Time
}
type MirrorSource string

const (
	MirrorSourceNone     MirrorSource = "disabled" // nothing applies
	MirrorSourceGlobal   MirrorSource = "global"
	MirrorSourceOverride MirrorSource = "override"
	MirrorSourceExcluded MirrorSource = "excluded"
)

// MirrorTarget is what one repository is mirrored to after resolution.
type MirrorTarget struct {
	Repo        RepoName
	Enabled     bool
	URL         string
	Cron        Cron // zero when !Enabled
	CronSpec    string
	AllBranches bool
	Source      MirrorSource
}

func mirrorURLParts(s string) (host, path string, err error) {
	bad := func() (string, string, error) {
		return "", "", fmt.Errorf("%w: mirror url must be an SSH host and repository path without credentials", ErrInvalid)
	}
	if strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) {
		return bad()
	}
	if strings.HasPrefix(s, "ssh://") {
		u, e := url.Parse(s)
		if e != nil || u.Hostname() == "" || u.RawQuery != "" || u.Fragment != "" {
			return bad()
		}
		if u.User != nil {
			if _, ok := u.User.Password(); ok {
				return bad()
			}
			if u.User.Username() == "" || strings.HasPrefix(u.User.Username(), "-") {
				return bad()
			}
		}
		if p := u.Port(); p != "" {
			n, e := strconv.Atoi(p)
			if e != nil || n < 1 || n > 65535 {
				return bad()
			}
		}
		host = u.Host
		path = strings.TrimPrefix(u.Path, "/")
	} else {
		if strings.Contains(s, "://") {
			return bad()
		}
		var ok bool
		host, path, ok = strings.Cut(s, ":")
		if !ok {
			return bad()
		}
		if strings.Contains(host, "@") {
			user, h, _ := strings.Cut(host, "@")
			if user == "" || strings.HasPrefix(user, "-") || strings.ContainsAny(user, ":/@") {
				return bad()
			}
			host = h
		}
		if strings.ContainsAny(host, "/@:") {
			return bad()
		}
	}
	if host == "" || strings.HasPrefix(host, "-") || path == "" || strings.HasPrefix(path, "-") || strings.Contains(path, "@") {
		return bad()
	}
	// Reject malformed bracketed addresses as well as empty hosts.
	if strings.HasPrefix(host, "[") {
		h := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
		if x, _, e := net.SplitHostPort(host); e == nil {
			h = strings.Trim(x, "[]")
		}
		if net.ParseIP(h) == nil {
			return bad()
		}
	}
	return host, path, nil
}

// forbiddenMirrorPrefixes are IP ranges that are not publicly routable and
// not already covered by netip.Addr's IsLoopback/IsPrivate/IsLinkLocal/etc.
var forbiddenMirrorPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),     // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"), // RFC 6598 shared address space (CGNAT)
	netip.MustParsePrefix("192.0.0.0/24"),  // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("198.18.0.0/15"), // RFC 2544 benchmarking
	netip.MustParsePrefix("240.0.0.0/4"),   // RFC 1112 reserved / limited broadcast
	// IPv6 ranges that embed an IPv4 address, which could be a private one.
	netip.MustParsePrefix("::/96"),          // RFC 4291 IPv4-compatible
	netip.MustParsePrefix("64:ff9b::/96"),   // RFC 6052 NAT64
	netip.MustParsePrefix("64:ff9b:1::/48"), // RFC 8215 local-use NAT64
	netip.MustParsePrefix("2002::/16"),      // RFC 3056 6to4
}

// CheckMirrorIP rejects loopback, private, link-local, multicast, unspecified,
// and non-publicly-routable IP addresses (including IPv4-mapped IPv6).
func CheckMirrorIP(ip netip.Addr) error {
	if !ip.IsValid() {
		return fmt.Errorf("%w: mirror target address is invalid", ErrInvalid)
	}
	ip = ip.Unmap().WithZone("")
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() {
		return fmt.Errorf("%w: mirror target address must be publicly routable", ErrInvalid)
	}
	for _, p := range forbiddenMirrorPrefixes {
		if p.Contains(ip) {
			return fmt.Errorf("%w: mirror target address must be publicly routable", ErrInvalid)
		}
	}
	return nil
}

// CheckMirrorHost validates that a mirror hostname or host[:port] is safe and
// not a loopback, localhost, or private/non-public IP literal.
func CheckMirrorHost(host string) error {
	h := host
	if stripped, _, err := net.SplitHostPort(h); err == nil {
		h = stripped
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	if h == "" {
		return fmt.Errorf("%w: mirror target host is empty", ErrInvalid)
	}
	// Reject shell metacharacters and unexpected characters in hostnames.
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == ':':
		default:
			return fmt.Errorf("%w: mirror target host contains invalid characters", ErrInvalid)
		}
	}
	lower := strings.TrimSuffix(strings.ToLower(h), ".")
	if lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return fmt.Errorf("%w: mirror target host must not be localhost", ErrInvalid)
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return CheckMirrorIP(ip)
	}
	return nil
}

// MirrorURLHost extracts the host (without port or brackets) from an SSH mirror URL.
func MirrorURLHost(s string) (string, error) {
	host, _, err := mirrorURLParts(s)
	if err != nil {
		return "", err
	}
	if stripped, _, err := net.SplitHostPort(host); err == nil {
		host = stripped
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), nil
}

// ValidateMirrorURL accepts "git@host:path" (scp-like, user optional, no ':' port) and
// "ssh://[user@]host[:port]/path". Anything else, an empty host, control chars, a private
// or loopback host, or a path starting with "-" is "%w: mirror url ..." with ErrInvalid.
// URL is never logged in full elsewhere: use RedactMirrorURL.
func ValidateMirrorURL(s string) error {
	host, _, err := mirrorURLParts(s)
	if err != nil {
		return err
	}
	return CheckMirrorHost(host)
}
func RedactMirrorURL(s string) string {
	h, p, e := mirrorURLParts(s)
	if e != nil {
		return "[invalid mirror URL]"
	}
	return h + ":" + p
}

// ExpandMirrorURL replaces MirrorRepoPlaceholder with repo (as a path segment, not escaped
// beyond RepoName's own charset). Returns ErrInvalid when the template has no placeholder.
func ExpandMirrorURL(template string, repo RepoName) (string, error) {
	if !strings.Contains(template, MirrorRepoPlaceholder) {
		return "", fmt.Errorf("%w: mirror url template needs {repo}", ErrInvalid)
	}
	return strings.ReplaceAll(template, MirrorRepoPlaceholder, repo.String()), nil
}
func mirrorCron(spec string) (Cron, error) {
	c, e := ParseCron(spec)
	if e != nil {
		return c, e
	}
	if gap := CronMinGap(c); gap > 0 && gap < MirrorMinInterval {
		return Cron{}, fmt.Errorf("%w: cron interval must be at least five minutes", ErrInvalid)
	}
	return c, nil
}

// ValidateMirrorGlobalConfig / ValidateMirrorRepoConfig return InvalidFieldsError with fields
// "url_template", "cron", "url": cron parsed with ParseCron and checked by CronMinGap >= MirrorMinInterval;
// url_template must contain the placeholder; when Enabled both are required.
func ValidateMirrorGlobalConfig(g MirrorGlobalConfig) error {
	return ValidateMirrorGlobalConfigWith(g, ValidateMirrorURL)
}

// ValidateMirrorGlobalConfigWith is ValidateMirrorGlobalConfig with another URL check, for
// deployments and tests that accept more than SSH URLs.
func ValidateMirrorGlobalConfigWith(g MirrorGlobalConfig, validateURL func(string) error) error {
	var fields []FieldViolation
	if g.Enabled || g.URLTemplate != "" {
		repo, _ := ParseRepoName("repo")
		u, e := ExpandMirrorURL(g.URLTemplate, repo)
		if e == nil {
			e = validateURL(u)
		}
		if e != nil {
			fields = append(fields, FieldViolation{"url_template", "must be an SSH URL template containing {repo}"})
		}
	}
	if g.Enabled || g.Cron != "" {
		if _, e := mirrorCron(g.Cron); e != nil {
			fields = append(fields, FieldViolation{"cron", e.Error()})
		}
	}
	if len(fields) > 0 {
		return &InvalidFieldsError{Fields: fields}
	}
	return nil
}
func ValidateMirrorRepoConfig(r MirrorRepoConfig) error {
	return ValidateMirrorRepoConfigWith(r, ValidateMirrorURL)
}

// ValidateMirrorRepoConfigWith is ValidateMirrorRepoConfig with another URL check.
func ValidateMirrorRepoConfigWith(r MirrorRepoConfig, validateURL func(string) error) error {
	var fields []FieldViolation
	if r.URL != "" {
		if e := validateURL(r.URL); e != nil {
			fields = append(fields, FieldViolation{"url", e.Error()})
		}
	}
	if r.Cron != "" {
		if _, e := mirrorCron(r.Cron); e != nil {
			fields = append(fields, FieldViolation{"cron", e.Error()})
		}
	}
	if len(fields) > 0 {
		return &InvalidFieldsError{Fields: fields}
	}
	return nil
}

// ResolveMirror: override wins even when global is disabled; else global, unless excluded.
func ResolveMirror(g MirrorGlobalConfig, r *MirrorRepoConfig, repo RepoName) (MirrorTarget, error) {
	return ResolveMirrorWith(g, r, repo, ValidateMirrorURL)
}

// ResolveMirrorWith is ResolveMirror with another URL check.
func ResolveMirrorWith(g MirrorGlobalConfig, r *MirrorRepoConfig, repo RepoName, validateURL func(string) error) (MirrorTarget, error) {
	t := MirrorTarget{Repo: repo, Source: MirrorSourceNone}
	if r != nil && r.URL != "" {
		t.URL = r.URL
		t.Source = MirrorSourceOverride
	} else if r != nil && r.Excluded {
		t.Source = MirrorSourceExcluded
		return t, nil
	} else if g.Enabled {
		var e error
		t.URL, e = ExpandMirrorURL(g.URLTemplate, repo)
		if e != nil {
			return t, e
		}
		t.Source = MirrorSourceGlobal
	} else {
		return t, nil
	}
	t.CronSpec = g.Cron
	t.AllBranches = g.AllBranches
	if r != nil {
		if r.Cron != "" {
			t.CronSpec = r.Cron
		}
		if r.AllBranches != nil {
			t.AllBranches = *r.AllBranches
		}
	}
	if e := validateURL(t.URL); e != nil {
		return t, e
	}
	// Mutation boundaries validate the minimum gap; resolution only parses.
	c, e := ParseCron(t.CronSpec)
	if e != nil {
		return t, e
	}
	t.Cron = c
	t.Enabled = true
	return t, nil
}
