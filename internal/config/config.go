// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config parses and validates the server configuration from the
// environment. It is a composition-root helper: only internal/app imports it, and it never
// reads the process environment itself, the caller passes a lookup function.
package config

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"bnema.dev/ermite/internal/mediapolicy"
)

// Variable names.
const (
	EnvVideoHosts     = "ERMITE_VIDEO_HOSTS"
	EnvAddr           = "ERMITE_ADDR"
	EnvPprofAddr      = "ERMITE_PPROF_ADDR"
	EnvDataDir        = "ERMITE_DATA_DIR"
	EnvPublicURL      = "ERMITE_PUBLIC_URL"
	EnvAdminToken     = "ERMITE_ADMIN_TOKEN"
	EnvTrustedProxies = "ERMITE_TRUSTED_PROXIES"
	EnvGit            = "ERMITE_GIT"
	EnvGitReader      = "ERMITE_GIT_READER"
	EnvSourceURL      = "ERMITE_SOURCE_URL"
	EnvLogLevel       = "ERMITE_LOG_LEVEL"
	EnvLogFormat      = "ERMITE_LOG_FORMAT"
	// EnvCommitterName and EnvCommitterEmail name the committer of the
	// commits ermite creates (squash merges, ADR 0022).
	EnvCommitterName  = "ERMITE_COMMITTER_NAME"
	EnvCommitterEmail = "ERMITE_COMMITTER_EMAIL"
	// EnvOwner is the owner login CI shows in the github context
	// ("<owner>/<repo>"); it follows the rules of repository names.
	EnvOwner = "ERMITE_OWNER"
	// EnvCILogRetention is how long CI runs, jobs, checks and logs are kept.
	EnvCILogRetention = "ERMITE_CI_LOG_RETENTION"
	// EnvCIPollTimeout is how long FetchJob holds a runner's call. Lower it
	// when a reverse proxy cuts idle responses sooner than the default 50 s.
	EnvCIPollTimeout = "ERMITE_CI_POLL_TIMEOUT"
	// EnvSecretsKey is the master key that encrypts CI secrets at rest: 32
	// random bytes in base64, provided by the deployment secret store like
	// ERMITE_ADMIN_TOKEN. Without it secrets cannot be set and jobs get none.
	EnvSecretsKey           = "ERMITE_SECRETS_KEY"
	EnvRunnerPriorityWindow = "ERMITE_RUNNER_PRIORITY_WINDOW"
	EnvRunnerPriorityGrace  = "ERMITE_RUNNER_PRIORITY_GRACE"
	// EnvCIArtifacts turns the CI artifacts (artifacts v4) off when "0" or
	// "false"; they are on by default.
	EnvCIArtifacts = "ERMITE_CI_ARTIFACTS"
	// EnvCIArtifactRetention is the default and longest retention of an
	// artifact, EnvCIArtifactQuota the space of the artifacts of one
	// repository, EnvCIArtifactMax the size of one artifact.
	EnvCIArtifactRetention = "ERMITE_CI_ARTIFACT_RETENTION"
	EnvCIArtifactQuota     = "ERMITE_CI_ARTIFACT_QUOTA"
	EnvCIArtifactMax       = "ERMITE_CI_ARTIFACT_MAX"
	EnvS3Bucket            = "ERMITE_S3_BUCKET"
	EnvS3Endpoint          = "ERMITE_S3_ENDPOINT"
	EnvS3Region            = "ERMITE_S3_REGION"
	EnvS3AccessKeyID       = "ERMITE_S3_ACCESS_KEY_ID"
	EnvS3SecretAccessKey   = "ERMITE_S3_SECRET_ACCESS_KEY"
	EnvS3ForcePathStyle    = "ERMITE_S3_FORCE_PATH_STYLE"
	EnvS3Prefix            = "ERMITE_S3_PREFIX"
	EnvReleaseAssetMax     = "ERMITE_RELEASE_ASSET_MAX"
	EnvReleaseAssetsMax    = "ERMITE_RELEASE_ASSETS_MAX"
	EnvReleaseQuota        = "ERMITE_RELEASE_QUOTA"
	EnvAttachmentMax       = "ERMITE_ATTACHMENT_MAX"
	EnvAttachmentQuota     = "ERMITE_ATTACHMENT_QUOTA"
	// EnvRobotsTxtFile is a file whose content replaces the default
	// robots.txt, read once at startup.
	EnvRobotsTxtFile = "ERMITE_ROBOTS_TXT_FILE"
	// EnvDepsEnabled turns the Bernard dependency checks off when "0" or
	// "false"; they are on by default.
	EnvDepsEnabled = "ERMITE_DEPS_ENABLED"
	// EnvDepsCheckAt is the cron expression (UTC) of the dependency checks.
	EnvDepsCheckAt = "ERMITE_DEPS_CHECK_AT"
	// EnvDepsAutoOpenAt is the five-field UTC cron of automatic merge request windows.
	EnvDepsAutoOpenAt = "ERMITE_DEPS_AUTO_OPEN_AT"
	// EnvDepsCooldown is how long a release must exist before Bernard
	// proposes it, EnvDepsSnooze how long a declined update stays quiet,
	// EnvDepsJobTimeout the time budget (timeout-minutes, rounded up to the
	// minute) of one dependency job once a runner has it; the wait for a runner
	// is the 24 hour queue timeout of CI.
	EnvDepsCooldown   = "ERMITE_DEPS_COOLDOWN"
	EnvDepsSnooze     = "ERMITE_DEPS_SNOOZE"
	EnvDepsJobTimeout = "ERMITE_DEPS_JOB_TIMEOUT"
	// EnvDepsRunnerLabel is the runner label of the dependency check jobs.
	EnvDepsRunnerLabel = "ERMITE_DEPS_RUNNER_LABEL"
	// EnvDepsConcurrency is the number of dependency runs at once (at least
	// one), EnvDepsAutoOpen turns the automatic merge requests off when "0"
	// or "false".
	EnvDepsConcurrency = "ERMITE_DEPS_CONCURRENCY"
	EnvDepsAutoOpen    = "ERMITE_DEPS_AUTO_OPEN"
	// EnvAnonRateLimit is the sustained rate of requests without a valid
	// credential per client, in requests per second; "0" turns the limit
	// off. EnvAnonRateBurst is how many such requests a client may make at
	// once.
	EnvAnonRateLimit = "ERMITE_ANON_RATE_LIMIT"
	EnvAnonRateBurst = "ERMITE_ANON_RATE_BURST"
	// EnvAnonWatchMax caps concurrent anonymous event streams per client.
	EnvAnonWatchMax = "ERMITE_ANON_WATCH_MAX"
	// EnvMirrorAcceptNewHostKeys opts in to OpenSSH trust-on-first-use
	// (StrictHostKeyChecking=accept-new) for mirror pushes when "1" or "true".
	// By default host keys must be pre-seeded in <data dir>/mirror_known_hosts
	// (StrictHostKeyChecking=yes).
	EnvMirrorAcceptNewHostKeys = "ERMITE_MIRROR_ACCEPT_NEW_HOST_KEYS"
)

// MaxRobotsTxtSize is the largest robots.txt file accepted. Google reads the
// first 500 KiB only.
const MaxRobotsTxtSize = 500 << 10

// SecretsKeyLen is the length of the secrets key in bytes (AES-256).
const SecretsKeyLen = 32

// Defaults.
const (
	DefaultAddr      = ":7341"
	DefaultGit       = "git"
	DefaultGitReader = GitReaderErmiteGit
	DefaultLogLevel  = "info"
	DefaultLogFormat = "json"
	// DefaultCommitterName is the committer name of the commits ermite creates.
	DefaultCommitterName = "ermite"
	// DefaultOwner is the owner login when ERMITE_OWNER is not set.
	DefaultOwner = "owner"
	// Defaults of the Bernard dependency checks.
	DefaultDepsCheckAt     = "0 6 * * *"
	DefaultDepsAutoOpenAt  = "0 6 * * 1"
	DefaultDepsCooldown    = 72 * time.Hour
	DefaultDepsSnooze      = 168 * time.Hour
	DefaultDepsJobTimeout  = 10 * time.Minute
	DefaultDepsRunnerLabel = "ubuntu-latest"
	DefaultDepsConcurrency = 1
	// DefaultAnonRateLimit and DefaultAnonRateBurst let a person browse and
	// clone without notice (a page is one request, its assets are not
	// counted, a clone is two or three) and hold a crawler to 2 requests/s.
	DefaultAnonRateLimit = 2.0
	DefaultAnonRateBurst = 60
	DefaultAnonWatchMax  = 4
)

// Bounds of ERMITE_ANON_RATE_LIMIT and ERMITE_ANON_RATE_BURST.
const (
	MinAnonRateLimit = 1.0 / 3600
	MaxAnonRateLimit = 10_000.0
	MaxAnonRateBurst = 100_000
	// MaxAnonWatchMax matches the general per-client watch limit.
	MaxAnonWatchMax = 16
)

// Values of ERMITE_GIT_READER.
const (
	// GitReaderCLI reads repositories with the git binary only.
	GitReaderCLI = "cli"
	// GitReaderErmiteGit reads them with the ermite-git library where it is
	// proven faster, and with the git binary elsewhere.
	GitReaderErmiteGit = "ermite-git"
)

// Bounds of ERMITE_CI_POLL_TIMEOUT. The upper bound keeps the poll under the 60 s
// that the runner waits for one FetchJob; the lower one stops runners from
// polling in a tight loop.
const (
	MinCIPollTimeout = time.Second
	MaxCIPollTimeout = 55 * time.Second
)

// MinAdminTokenLen is the shortest accepted admin token, in characters.
const MinAdminTokenLen = 32

// Config is the validated server configuration.
type Config struct {
	// VideoHosts are exact external hosts allowed to load README videos.
	VideoHosts []string
	// Addr is the listen address, "host:port".
	Addr string
	// PprofAddr is the loopback "host:port" of the pprof listener; empty
	// disables it.
	PprofAddr string
	// DataDir is the absolute, clean data root.
	DataDir string
	// PublicURL is the base URL without a trailing slash.
	PublicURL string
	// AdminTokenHash is the SHA-256 of the admin token. The token itself is
	// dropped; compare with a constant-time function.
	AdminTokenHash [sha256.Size]byte
	// TrustedProxies are the networks allowed to set X-Forwarded-For.
	TrustedProxies []netip.Prefix
	// Git is the git executable, a name or a path.
	Git string
	// GitReader is GitReaderCLI or GitReaderErmiteGit.
	GitReader string
	// SourceURL is the link to the source of the running version.
	SourceURL string
	// LogLevel is one of trace, debug, info, warn, error.
	LogLevel string
	// LogFormat is json or console.
	LogFormat string
	// CommitterName and CommitterEmail are recorded as the committer of the
	// commits ermite creates. The email defaults to "ermite@<host of
	// PublicURL>".
	CommitterName, CommitterEmail string
	// Owner is the owner login of the github context of CI runs.
	Owner string
	// CIRetention is how long CI data is kept; 0 (variable unset) leaves the
	// default to the CI use case.
	CIRetention time.Duration
	// CIPollTimeout is how long FetchJob holds a call; 0 (variable unset)
	// leaves the default to the CI use case.
	CIPollTimeout time.Duration
	// Runner priority durations are positive; unset leaves the CI use case defaults.
	RunnerPriorityWindow, RunnerPriorityGrace time.Duration
	// SecretsKey is the decoded ERMITE_SECRETS_KEY (SecretsKeyLen bytes); nil
	// when the variable is unset. It is a secret: never log it or put it in an
	// error.
	SecretsKey []byte
	// CIArtifacts is false when ERMITE_CI_ARTIFACTS turns the artifacts off.
	CIArtifacts bool
	// CIArtifactRetention, CIArtifactQuota and CIArtifactMax are the limits of
	// the artifacts; 0 (variable unset) leaves the default to the CI use case.
	CIArtifactRetention time.Duration
	CIArtifactQuota     int64
	CIArtifactMax       int64
	// S3Bucket selects S3; empty selects local disk. Credentials are secrets.
	S3Bucket, S3Endpoint, S3Region, S3AccessKeyID, S3SecretAccessKey, S3Prefix string
	S3ForcePathStyle                                                           bool
	// Zero release limits leave defaults to the release use case.
	ReleaseAssetMax, ReleaseQuota  int64
	ReleaseAssetsMax               int
	AttachmentMax, AttachmentQuota int64
	// RobotsTxt is the content of ERMITE_ROBOTS_TXT_FILE; nil when unset, which
	// serves the default robots.txt.
	RobotsTxt []byte
	// DepsEnabled is false when ERMITE_DEPS_ENABLED turns Bernard off.
	DepsEnabled bool
	// DepsCheckAt is the cron expression (UTC) of the dependency checks.
	DepsCheckAt string
	// DepsAutoOpenAt is the five-field UTC cron of automatic merge request windows.
	DepsAutoOpenAt string
	// DepsCooldown, DepsSnooze and DepsJobTimeout are positive durations.
	DepsCooldown, DepsSnooze, DepsJobTimeout time.Duration
	// DepsRunnerLabel is the runner label of the check jobs; never empty.
	DepsRunnerLabel string
	// DepsConcurrency is the dependency run limit, at least one.
	DepsConcurrency int
	// DepsAutoOpen is false when ERMITE_DEPS_AUTO_OPEN turns it off.
	DepsAutoOpen bool
	// AnonRateLimit is the sustained rate of anonymous requests per client,
	// per second; 0 turns the limit off. AnonRateBurst is the burst.
	AnonRateLimit float64
	AnonRateBurst int
	// AnonWatchMax is the per-client anonymous stream cap; zero disables it.
	AnonWatchMax int
	// MirrorAcceptNewHostKeys opts in to StrictHostKeyChecking=accept-new for
	// mirror pushes; false (default) requires pre-seeded known_hosts entries
	// (StrictHostKeyChecking=yes).
	MirrorAcceptNewHostKeys bool
}

// Error lists every configuration problem found, in variable order.
type Error struct {
	Problems []string
}

// Error implements error.
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("invalid configuration:")
	for _, p := range e.Problems {
		b.WriteString("\n  - ")
		b.WriteString(p)
	}
	return b.String()
}

// Load reads the configuration through lookup, which returns the value of a
// variable, or "" when it is unset (os.Getenv fits). An empty value counts as
// unset. All problems are reported together in an *Error. Messages name the
// variable and never contain the admin token.
func Load(get func(string) string) (Config, error) {
	var problems []string
	bad := func(key, format string, args ...any) {
		problems = append(problems, key+": "+fmt.Sprintf(format, args...))
	}
	get = resolveFiles(get, &problems)
	var c Config
	var hostErr error
	c.VideoHosts, hostErr = mediapolicy.Parse(get(EnvVideoHosts))
	if hostErr != nil {
		bad(EnvVideoHosts, "%v", hostErr)
	}

	c.Addr = get(EnvAddr)
	if c.Addr == "" {
		c.Addr = DefaultAddr
	} else if err := validateAddr(c.Addr); err != nil {
		bad(EnvAddr, "%v", err)
	}

	if c.PprofAddr = get(EnvPprofAddr); c.PprofAddr != "" {
		if err := validateLoopbackAddr(c.PprofAddr); err != nil {
			bad(EnvPprofAddr, "%v", err)
		}
	}

	switch dir := get(EnvDataDir); {
	case dir == "":
		bad(EnvDataDir, "required")
	case !filepath.IsAbs(dir):
		bad(EnvDataDir, "must be an absolute path")
	default:
		c.DataDir = filepath.Clean(dir)
	}

	publicOK := false
	if raw := get(EnvPublicURL); raw == "" {
		bad(EnvPublicURL, "required")
	} else if u, err := parseURL(raw, false); err != nil {
		bad(EnvPublicURL, "%v", err)
	} else {
		c.PublicURL = u
		publicOK = true
	}

	if token := get(EnvAdminToken); token == "" {
		bad(EnvAdminToken, "required")
	} else if n := utf8.RuneCountInString(token); n < MinAdminTokenLen {
		bad(EnvAdminToken, "must be at least %d characters (got %d)", MinAdminTokenLen, n)
	} else {
		c.AdminTokenHash = sha256.Sum256([]byte(token))
	}

	if raw := get(EnvTrustedProxies); raw != "" {
		prefixes, err := parseCIDRs(raw)
		if err != nil {
			bad(EnvTrustedProxies, "%v", err)
		}
		c.TrustedProxies = prefixes
	}

	c.Git = get(EnvGit)
	if c.Git == "" {
		c.Git = DefaultGit
	}

	c.GitReader = strings.ToLower(strings.TrimSpace(get(EnvGitReader)))
	switch c.GitReader {
	case "":
		c.GitReader = DefaultGitReader
	case GitReaderCLI, GitReaderErmiteGit:
	default:
		bad(EnvGitReader, "must be %s or %s (got %q)", GitReaderCLI, GitReaderErmiteGit, get(EnvGitReader))
	}

	switch raw := get(EnvSourceURL); {
	case raw != "":
		if u, err := parseURL(raw, true); err != nil {
			bad(EnvSourceURL, "%v", err)
		} else {
			c.SourceURL = u
		}
	case publicOK:
		c.SourceURL = c.PublicURL + "/ermite"
	}

	c.LogLevel = strings.ToLower(get(EnvLogLevel))
	switch c.LogLevel {
	case "":
		c.LogLevel = DefaultLogLevel
	case "trace", "debug", "info", "warn", "error":
	default:
		bad(EnvLogLevel, "must be one of trace, debug, info, warn, error (got %q)", get(EnvLogLevel))
	}

	c.LogFormat = strings.ToLower(get(EnvLogFormat))
	switch c.LogFormat {
	case "":
		c.LogFormat = DefaultLogFormat
	case "json", "console":
	default:
		bad(EnvLogFormat, "must be json or console (got %q)", get(EnvLogFormat))
	}

	c.CommitterName = strings.TrimSpace(get(EnvCommitterName))
	if c.CommitterName == "" {
		c.CommitterName = DefaultCommitterName
	} else if err := validateIdentity(c.CommitterName); err != nil {
		bad(EnvCommitterName, "%v", err)
	}
	c.CommitterEmail = strings.TrimSpace(get(EnvCommitterEmail))
	switch {
	case c.CommitterEmail != "":
		if err := validateIdentity(c.CommitterEmail); err != nil {
			bad(EnvCommitterEmail, "%v", err)
		} else if !strings.Contains(c.CommitterEmail, "@") || strings.ContainsAny(c.CommitterEmail, " \t") {
			bad(EnvCommitterEmail, "must be an email address such as ermite@example.org")
		}
	case publicOK:
		u, _ := url.Parse(c.PublicURL)
		c.CommitterEmail = "ermite@" + u.Hostname()
	}

	// The name rules of the owner are those of repository names (the domain);
	// config imports nothing, so internal/app checks them (see loadConfig).
	c.Owner = strings.TrimSpace(get(EnvOwner))
	if c.Owner == "" {
		c.Owner = DefaultOwner
	}

	if raw := strings.TrimSpace(get(EnvCILogRetention)); raw != "" {
		d, err := parseRetention(raw)
		if err != nil {
			bad(EnvCILogRetention, "%v", err)
		} else {
			c.CIRetention = d
		}
	}

	if raw := strings.TrimSpace(get(EnvCIPollTimeout)); raw != "" {
		d, err := time.ParseDuration(raw)
		switch {
		case err != nil:
			bad(EnvCIPollTimeout, "must be a duration such as 25s (got %q)", raw)
		case d < MinCIPollTimeout || d > MaxCIPollTimeout:
			bad(EnvCIPollTimeout, "must be between %v and %v (got %q)", MinCIPollTimeout, MaxCIPollTimeout, raw)
		default:
			c.CIPollTimeout = d
		}
	}

	for _, v := range []struct {
		env string
		dst *time.Duration
	}{
		{EnvRunnerPriorityWindow, &c.RunnerPriorityWindow},
		{EnvRunnerPriorityGrace, &c.RunnerPriorityGrace},
	} {
		if raw := strings.TrimSpace(get(v.env)); raw != "" {
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				bad(v.env, "must be a positive duration such as 30s (got %q)", raw)
			} else if v.env == EnvRunnerPriorityGrace && d >= 24*time.Hour {
				// Match the server's CI queue timeout (domain.CIQueueTimeout).
				bad(v.env, "must be less than the 24h CI queue timeout (got %q)", raw)
			} else {
				*v.dst = d
			}
		}
	}

	if raw := strings.TrimSpace(get(EnvSecretsKey)); raw != "" {
		// The message never repeats the value.
		if key, ok := decodeSecretsKey(raw); !ok {
			bad(EnvSecretsKey, "must be %d random bytes in base64 (for example `head -c 32 /dev/urandom | base64`)", SecretsKeyLen)
		} else {
			c.SecretsKey = key
		}
	}

	switch raw := strings.ToLower(strings.TrimSpace(get(EnvCIArtifacts))); raw {
	case "", "1", "true":
		c.CIArtifacts = true
	case "0", "false":
	default:
		bad(EnvCIArtifacts, "must be 0, 1, false or true (got %q)", raw)
	}
	if raw := strings.TrimSpace(get(EnvCIArtifactRetention)); raw != "" {
		d, err := parseRetention(raw)
		switch {
		case err != nil:
			bad(EnvCIArtifactRetention, "%v", err)
		case d < 24*time.Hour:
			bad(EnvCIArtifactRetention, "must be at least one day (got %q)", raw)
		default:
			c.CIArtifactRetention = d
		}
	}
	for _, v := range []struct {
		env string
		dst *int64
	}{{EnvCIArtifactQuota, &c.CIArtifactQuota}, {EnvCIArtifactMax, &c.CIArtifactMax}} {
		if raw := strings.TrimSpace(get(v.env)); raw != "" {
			n, err := parseSize(raw)
			if err != nil {
				bad(v.env, "%v", err)
			} else {
				*v.dst = n
			}
		}
	}

	if path := strings.TrimSpace(get(EnvRobotsTxtFile)); path != "" {
		body, err := readRobotsTxt(path)
		if err != nil {
			bad(EnvRobotsTxtFile, "%v", err)
		} else {
			c.RobotsTxt = body
		}
	}

	loadDeps(get, &c, bad)

	loadAnonRate(get, &c, bad)
	switch raw := strings.ToLower(strings.TrimSpace(get(EnvMirrorAcceptNewHostKeys))); raw {
	case "", "0", "false":
	case "1", "true":
		c.MirrorAcceptNewHostKeys = true
	default:
		bad(EnvMirrorAcceptNewHostKeys, "must be 0, 1, false or true (got %q)", raw)
	}
	loadStorage(get, &c, &problems)
	if len(problems) > 0 {
		return Config{}, &Error{Problems: problems}
	}
	return c, nil
}

// loadDeps reads the Bernard dependency check settings.
func loadDeps(get func(string) string, c *Config, bad func(key, format string, args ...any)) {
	switch raw := strings.ToLower(strings.TrimSpace(get(EnvDepsEnabled))); raw {
	case "", "1", "true":
		c.DepsEnabled = true
	case "0", "false":
	default:
		bad(EnvDepsEnabled, "must be 0, 1, false or true (got %q)", raw)
	}

	c.DepsCheckAt = strings.TrimSpace(get(EnvDepsCheckAt))
	if c.DepsCheckAt == "" {
		c.DepsCheckAt = DefaultDepsCheckAt
	}
	c.DepsAutoOpenAt = strings.TrimSpace(get(EnvDepsAutoOpenAt))
	if c.DepsAutoOpenAt == "" {
		c.DepsAutoOpenAt = DefaultDepsAutoOpenAt
	}
	// The cron syntax is the domain's; config imports nothing, so internal/app
	// checks it (see loadConfig).

	for _, v := range []struct {
		env string
		def time.Duration
		dst *time.Duration
	}{
		{EnvDepsCooldown, DefaultDepsCooldown, &c.DepsCooldown},
		{EnvDepsSnooze, DefaultDepsSnooze, &c.DepsSnooze},
		{EnvDepsJobTimeout, DefaultDepsJobTimeout, &c.DepsJobTimeout},
	} {
		*v.dst = v.def
		if raw := strings.TrimSpace(get(v.env)); raw != "" {
			d, err := time.ParseDuration(raw)
			switch {
			case err != nil:
				bad(v.env, "must be a duration such as 72h (got %q)", raw)
			case d <= 0:
				bad(v.env, "must be greater than zero (got %q)", raw)
			default:
				*v.dst = d
			}
		}
	}

	c.DepsRunnerLabel = strings.TrimSpace(get(EnvDepsRunnerLabel))
	if c.DepsRunnerLabel == "" {
		c.DepsRunnerLabel = DefaultDepsRunnerLabel
	}

	c.DepsConcurrency = DefaultDepsConcurrency
	if raw := strings.TrimSpace(get(EnvDepsConcurrency)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			bad(EnvDepsConcurrency, "must be an integer of at least 1 (got %q)", raw)
		} else {
			c.DepsConcurrency = n
		}
	}
	switch raw := strings.ToLower(strings.TrimSpace(get(EnvDepsAutoOpen))); raw {
	case "", "1", "true":
		c.DepsAutoOpen = true
	case "0", "false":
	default:
		bad(EnvDepsAutoOpen, "must be 0, 1, false or true (got %q)", raw)
	}
}

// readRobotsTxt reads the robots.txt file at path: a regular file, nonempty,
// at most MaxRobotsTxtSize bytes. It never reads more than one byte past the
// limit, whatever the file.
func readRobotsTxt(path string) ([]byte, error) {
	cannotRead := func(err error) error {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err // the path is already in the message
		}
		return fmt.Errorf("cannot read %q: %w", path, err)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, cannotRead(err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, cannotRead(err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%q is not a regular file", path)
	}
	body, err := io.ReadAll(io.LimitReader(f, MaxRobotsTxtSize+1))
	switch {
	case err != nil:
		return nil, cannotRead(err)
	case len(body) == 0:
		return nil, fmt.Errorf("%q is empty", path)
	case len(body) > MaxRobotsTxtSize:
		return nil, fmt.Errorf("%q is larger than %d KiB", path, MaxRobotsTxtSize>>10)
	}
	return body, nil
}

// loadAnonRate reads the limit of anonymous requests.
func loadAnonRate(get func(string) string, c *Config, bad func(key, format string, args ...any)) {
	c.AnonRateLimit, c.AnonRateBurst = DefaultAnonRateLimit, DefaultAnonRateBurst
	if raw := strings.TrimSpace(get(EnvAnonRateLimit)); raw != "" {
		r, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(r) || r > MaxAnonRateLimit || (r < MinAnonRateLimit && !(r == 0 && zeroRateLiteral(raw))) {
			bad(EnvAnonRateLimit, "must be 0 (off) or a number of requests per second from 1/3600 to %g (got %q)", MaxAnonRateLimit, raw)
		} else {
			c.AnonRateLimit = r
		}
	}
	if raw := strings.TrimSpace(get(EnvAnonRateBurst)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > MaxAnonRateBurst {
			bad(EnvAnonRateBurst, "must be a whole number of requests from 1 to %d (got %q)", MaxAnonRateBurst, raw)
		} else {
			c.AnonRateBurst = n
		}
	}
	c.AnonWatchMax = DefaultAnonWatchMax
	if raw := strings.TrimSpace(get(EnvAnonWatchMax)); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 || n > MaxAnonWatchMax {
			bad(EnvAnonWatchMax, "must be a whole number from 0 (off) to %d (got %q)", MaxAnonWatchMax, raw)
		} else {
			c.AnonWatchMax = n
		}
	}
}

// zeroRateLiteral distinguishes a syntactic zero from a nonzero number that
// ParseFloat rounded to zero. Call only after ParseFloat accepts the syntax.
func zeroRateLiteral(raw string) bool {
	raw = strings.TrimLeft(raw, "+-")
	exp := "eE"
	if strings.HasPrefix(raw, "0x") || strings.HasPrefix(raw, "0X") {
		raw = raw[2:]
		exp = "pP"
	}
	if i := strings.IndexAny(raw, exp); i >= 0 {
		raw = raw[:i]
	}
	return strings.Trim(raw, "0._") == ""
}

// resolveFiles resolves only the four supported secrets, once at startup.
// Neither file paths, file errors nor secret contents enter diagnostics.
func resolveFiles(get func(string) string, problems *[]string) func(string) string {
	values := make(map[string]string)
	for _, key := range []string{EnvAdminToken, EnvSecretsKey, EnvS3AccessKeyID, EnvS3SecretAccessKey} {
		value, file := get(key), get(key+"_FILE")
		if value != "" && file != "" {
			*problems = append(*problems, key+": cannot set both variable and _FILE")
		} else if file != "" {
			data, err := os.ReadFile(file)
			if err != nil {
				*problems = append(*problems, key+"_FILE: cannot read secret file")
			} else {
				value = strings.TrimRight(string(data), "\r\n")
				if value == "" {
					*problems = append(*problems, key+"_FILE: secret file is empty")
				}
			}
		}
		values[key] = value
	}
	return func(key string) string {
		if value, ok := values[key]; ok {
			return value
		}
		return get(key)
	}
}

func loadStorage(get func(string) string, c *Config, problems *[]string) {
	bad := func(key, message string) { *problems = append(*problems, key+": "+message) }
	c.S3Bucket = get(EnvS3Bucket)
	c.S3Endpoint = get(EnvS3Endpoint)
	c.S3Region = get(EnvS3Region)
	c.S3AccessKeyID = get(EnvS3AccessKeyID)
	c.S3SecretAccessKey = get(EnvS3SecretAccessKey)
	c.S3Prefix = strings.Trim(get(EnvS3Prefix), "/")
	if c.S3Prefix != "" {
		valid := len(c.S3Prefix) <= 512
		for _, part := range strings.Split(c.S3Prefix, "/") {
			if part == "" || part == "." || part == ".." {
				valid = false
			}
		}
		for _, r := range c.S3Prefix {
			if r < 0x21 || r > 0x7e || r == '\\' {
				valid = false
			}
		}
		if !valid {
			bad(EnvS3Prefix, "must be an ASCII key prefix without empty, dot or dot-dot segments")
		}
		c.S3Prefix += "/"
	}
	if c.S3Endpoint != "" {
		if endpoint, err := parseURL(c.S3Endpoint, false); err != nil {
			bad(EnvS3Endpoint, "must be an http(s) URL without credentials, path, query or fragment")
		} else {
			c.S3Endpoint = endpoint
		}
	}
	switch get(EnvS3ForcePathStyle) {
	case "", "0", "false":
	case "1", "true":
		c.S3ForcePathStyle = true
	default:
		bad(EnvS3ForcePathStyle, "must be 0, 1, false or true")
	}
	if c.S3Bucket != "" {
		for _, v := range []struct{ key, value string }{{EnvS3Region, c.S3Region}, {EnvS3AccessKeyID, c.S3AccessKeyID}, {EnvS3SecretAccessKey, c.S3SecretAccessKey}} {
			if strings.TrimSpace(v.value) == "" {
				bad(v.key, "required when ERMITE_S3_BUCKET is set")
			}
		}
	}
	c.AttachmentMax, c.AttachmentQuota = 10<<20, 500<<20
	for _, v := range []struct {
		key string
		dst *int64
	}{
		{EnvReleaseAssetMax, &c.ReleaseAssetMax}, {EnvReleaseQuota, &c.ReleaseQuota},
		{EnvAttachmentMax, &c.AttachmentMax}, {EnvAttachmentQuota, &c.AttachmentQuota},
	} {
		if raw := strings.TrimSpace(get(v.key)); raw != "" {
			n, err := parseSize(raw)
			if err != nil {
				bad(v.key, err.Error())
			} else {
				*v.dst = n
			}
		}
	}
	if raw := get(EnvReleaseAssetsMax); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			bad(EnvReleaseAssetsMax, "must be a positive integer")
		} else {
			c.ReleaseAssetsMax = n
		}
	}
}

// sizeUnits are the suffixes of parseSize, longest first.
var sizeUnits = []struct {
	suffix string
	mult   int64
}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}}

// parseSize reads a size in bytes: a number with an optional suffix B, KiB,
// MiB, GiB or TiB ("10GiB", "512 MiB"), from 1 MiB to 1 PiB.
func parseSize(raw string) (int64, error) {
	num, mult := raw, int64(1)
	for _, u := range sizeUnits {
		if n, ok := strings.CutSuffix(raw, u.suffix); ok {
			num, mult = strings.TrimSpace(n), u.mult
			break
		}
	}
	n, err := strconv.ParseInt(num, 10, 64)
	if err != nil || n < 1 || n > (1<<50)/mult || n*mult < 1<<20 {
		return 0, fmt.Errorf("must be a size from 1MiB to 1024TiB such as 10GiB (got %q)", raw)
	}
	return n * mult, nil
}

// decodeSecretsKey reads 32 bytes in standard or URL-safe base64, with or
// without padding.
func decodeSecretsKey(raw string) ([]byte, bool) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if key, err := enc.DecodeString(raw); err == nil {
			return key, len(key) == SecretsKeyLen
		}
	}
	return nil, false
}

// parseRetention reads a duration in days ("90d") or in Go's syntax ("720h"),
// at least one hour.
func parseRetention(raw string) (time.Duration, error) {
	var d time.Duration
	if days, ok := strings.CutSuffix(raw, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n < 1 || n > 36500 {
			return 0, fmt.Errorf("must be a number of days such as 90d (got %q)", raw)
		}
		d = time.Duration(n) * 24 * time.Hour
	} else {
		var err error
		if d, err = time.ParseDuration(raw); err != nil {
			return 0, fmt.Errorf("must be a duration such as 90d or 720h (got %q)", raw)
		}
	}
	if d < time.Hour {
		return 0, fmt.Errorf("must be at least one hour (got %q)", raw)
	}
	return d, nil
}

// validateIdentity accepts a name or an email address for a Git identity: valid
// UTF-8 without control characters or the angle brackets and line breaks that
// Git does not allow in an identity.
func validateIdentity(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("must be valid UTF-8")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' {
			return fmt.Errorf("must not contain control characters, '<' or '>'")
		}
	}
	return nil
}

func validateAddr(addr string) error {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port, such as %q (%v)", DefaultAddr, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("port must be a number from 1 to 65535 (got %q)", port)
	}
	return nil
}

// validateLoopbackAddr accepts a host:port whose host is localhost or a
// loopback IP literal.
func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("must be host:port, such as %q (%v)", "127.0.0.1:6060", err)
	}
	if err := validateAddr(addr); err != nil {
		return err
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("host must be localhost or a loopback IP such as 127.0.0.1 (got %q)", host)
}

// parseURL accepts an http(s) URL with a host and no credentials, query or
// fragment, and returns it without a trailing slash. A path is accepted only
// with allowPath.
func parseURL(raw string, allowPath bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("not a valid URL: %v", err)
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", fmt.Errorf("scheme must be http or https (got %q)", u.Scheme)
	case u.Host == "" || u.Hostname() == "":
		return "", fmt.Errorf("host is missing")
	case u.User != nil:
		return "", fmt.Errorf("must not contain credentials")
	case !allowPath && u.Path != "" && u.Path != "/":
		return "", fmt.Errorf("must not contain a path (got %q)", u.Path)
	case u.RawQuery != "" || u.ForceQuery:
		return "", fmt.Errorf("must not contain a query")
	case u.Fragment != "" || strings.Contains(raw, "#"):
		return "", fmt.Errorf("must not contain a fragment")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

// interfaceAddrs returns addresses only from interfaces that are up.
var interfaceAddrs = upInterfaceAddrs

func upInterfaceAddrs() ([]net.Addr, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []net.Addr
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		out = append(out, addrs...)
	}
	return out, nil
}

func selfPrefixes() ([]netip.Prefix, error) {
	addrs, err := interfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("resolve self: %w", err)
	}
	var out []netip.Prefix
	for _, addr := range addrs {
		p, err := netip.ParsePrefix(addr.String())
		if err != nil {
			return nil, fmt.Errorf("resolve self address %q: %w", addr, err)
		}
		ip := p.Addr().Unmap()
		if (!ip.IsGlobalUnicast() && !ip.IsLoopback()) || ip.IsLinkLocalUnicast() {
			continue
		}
		out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("self resolves to no eligible host addresses")
	}
	return out, nil
}

func parseCIDRs(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	seen := make(map[netip.Prefix]bool)
	add := func(p netip.Prefix) {
		p = p.Masked()
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("empty entry in the comma-separated list")
		}
		if part == "self" {
			prefixes, err := selfPrefixes()
			if err != nil {
				return nil, err
			}
			for _, p := range prefixes {
				add(p)
			}
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not self or a CIDR such as 10.0.0.0/8 or fd00::/8", part)
		}
		add(p)
	}
	return out, nil
}
