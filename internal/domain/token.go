// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// TokenSecretPrefix starts every token secret.
const TokenSecretPrefix = "ermite_"

// Scope is one permission of a stored token.
type Scope string

// The scopes of ADR 0006. The last three only matter after v1 and are defined
// now so that the token format never changes.
const (
	// ScopeRepoRead reads private repositories.
	ScopeRepoRead Scope = "repo:read"
	// ScopeRepoWrite pushes and creates a repository on first push.
	ScopeRepoWrite Scope = "repo:write"
	// ScopeRepoAdmin deletes a repository and changes its visibility or description.
	ScopeRepoAdmin Scope = "repo:admin"
	// ScopeMRWrite creates, comments on and closes merge requests.
	ScopeMRWrite Scope = "mr:write"
	// ScopeMRMerge merges, and deletes the merged source branch on request.
	ScopeMRMerge Scope = "mr:merge"
	// ScopeMRForceMerge bypasses failing or unfinished merge checks.
	ScopeMRForceMerge Scope = "mr:force-merge"
	// ScopeMRReview sets a verdict on a merge request.
	ScopeMRReview Scope = "mr:review"
	// ScopeCIWrite re-runs or cancels CI runs.
	ScopeCIWrite Scope = "ci:write"
	// ScopeSecretsWrite sets and deletes secrets and variables.
	ScopeSecretsWrite Scope = "secrets:write"
	// ScopeRunnerRegister registers a CI runner.
	ScopeRunnerRegister Scope = "runner:register"
	// ScopeTokenAdmin creates, lists and revokes stored tokens.
	ScopeTokenAdmin Scope = "token:admin"
	// ScopeIssueWrite creates, comments on, closes and reopens issues. Moderation
	// is not part of it: it stays with the owner.
	ScopeIssueWrite Scope = "issue:write"
	// ScopeReleaseWrite creates, edits and deletes releases and their assets.
	ScopeReleaseWrite Scope = "release:write"
	// ScopeJournalRead reads the activity journal and the unreleased commits
	// of every repository within the token's list, private ones included.
	ScopeJournalRead Scope = "journal:read"
	// ScopeReleaseDraft creates draft releases, edits drafts that stay drafts
	// and manages their assets. It never publishes, unpublishes or changes a
	// published release, nor deletes releases.
	ScopeReleaseDraft Scope = "release:draft"
)

// AllScopes returns the fifteen scopes in a stable order.
func AllScopes() []Scope {
	return []Scope{
		ScopeRepoRead, ScopeRepoWrite, ScopeRepoAdmin,
		ScopeMRWrite, ScopeMRMerge, ScopeMRForceMerge, ScopeMRReview,
		ScopeCIWrite, ScopeSecretsWrite, ScopeRunnerRegister,
		ScopeTokenAdmin,
		ScopeIssueWrite, ScopeReleaseWrite, ScopeJournalRead,
		ScopeReleaseDraft,
	}
}

// ParseScope parses the text form of a scope, such as "repo:read".
func ParseScope(s string) (Scope, error) {
	sc := Scope(s)
	if slices.Contains(AllScopes(), sc) {
		return sc, nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidScope, s)
}

// String returns the scope as text.
func (s Scope) String() string { return string(s) }

// TokenHash is the SHA-256 of a token secret. Secrets are never stored.
type TokenHash [sha256.Size]byte

// HashTokenSecret returns the hash of a token secret.
func HashTokenSecret(secret string) TokenHash { return sha256.Sum256([]byte(secret)) }

// String returns the hash as lowercase hex.
func (h TokenHash) String() string { return hex.EncodeToString(h[:]) }

// Token is a stored credential: what it may do, where, and until when.
type Token struct {
	// ID identifies the token; it is not secret.
	ID    string
	Label string
	Hash  TokenHash
	// Scopes is never empty.
	Scopes []Scope
	// Repos is for display only and grants nothing: the names of the
	// repositories of RepoIDs that still exist. Stores fill it where tokens
	// are listed (TokenStore.List); Get, FindByHash and authorization use
	// RepoIDs only.
	Repos []RepoName
	// RepoIDs is the repository grant of a restricted token, deleted
	// repositories included (they match no repository).
	RepoIDs []RepoID `json:"-"`
	// ReposRestricted distinguishes an empty grant (no repository) from an
	// unrestricted token (every repository).
	ReposRestricted bool `json:"-"`
	// BranchPrefixes limits the branches the token may write to those under
	// one of these prefixes (each ends with "/"); empty means every branch.
	// A limited token cannot write tags or other refs, nor create repositories.
	BranchPrefixes []string
	// ExpiresAt is the zero time for a token that never expires.
	ExpiresAt  time.Time
	CreatedAt  time.Time
	LastUsedAt time.Time // zero until first used
}

// RepoLimited reports whether the token is limited to repositories, even
// when every repository of its grant was deleted. Names without IDs count as
// a limit (fail closed).
func (t Token) RepoLimited() bool {
	return t.ReposRestricted || len(t.RepoIDs) != 0 || len(t.Repos) != 0
}

// Expired reports whether the token is no longer valid at now.
func (t Token) Expired(now time.Time) bool {
	return !t.ExpiresAt.IsZero() && !now.Before(t.ExpiresAt)
}

const (
	// MaxBranchPrefixLen is the longest branch prefix, in bytes.
	MaxBranchPrefixLen = 100
	// MaxBranchPrefixes is the most branch prefixes of a token.
	MaxBranchPrefixes = 8
)

// ParseBranchPrefix validates a branch prefix such as "agent/claude/": it ends
// with "/", the rest is a valid branch name, and it has at most
// MaxBranchPrefixLen bytes. Errors match ErrInvalidToken.
func ParseBranchPrefix(s string) (string, error) {
	if len(s) > MaxBranchPrefixLen {
		return "", fmt.Errorf("%w: branch prefix is longer than %d bytes", ErrInvalidToken, MaxBranchPrefixLen)
	}
	name, ok := strings.CutSuffix(s, "/")
	if !ok {
		return "", fmt.Errorf("%w: branch prefix %q must end with /", ErrInvalidToken, s)
	}
	if _, err := ParseBranchName(name); err != nil {
		return "", fmt.Errorf("%w: branch prefix %q: %w", ErrInvalidToken, s, err)
	}
	return s, nil
}

// ParseBranchPrefixes validates a list of branch prefixes: at most
// MaxBranchPrefixes, each valid, duplicates removed, order kept. Errors match
// ErrInvalidToken. The result is nil for an empty list.
func ParseBranchPrefixes(in []string) ([]string, error) {
	var out []string
	for _, s := range in {
		p, err := ParseBranchPrefix(s)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	if len(out) > MaxBranchPrefixes {
		return nil, fmt.Errorf("%w: at most %d branch prefixes", ErrInvalidToken, MaxBranchPrefixes)
	}
	return out, nil
}
