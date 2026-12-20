// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Visibility is the access level of a repository.
type Visibility string

// Visibility values.
const (
	// VisibilityPrivate hides the repository from anonymous callers.
	VisibilityPrivate Visibility = "private"
	// VisibilityPublic lets anonymous callers read the repository.
	VisibilityPublic Visibility = "public"
)

// ParseVisibility parses "public" or "private".
func ParseVisibility(s string) (Visibility, error) {
	switch v := Visibility(s); v {
	case VisibilityPublic, VisibilityPrivate:
		return v, nil
	}
	return "", fmt.Errorf("%w: %q (want public or private)", ErrInvalidVisibility, s)
}

// String returns the visibility as text.
func (v Visibility) String() string { return string(v) }

// RepoID is the opaque, immutable identity of a repository.
type RepoID string

// RepoScopeMarker starts the rendering of a repository ID as a scope (Scope).
// It is not a valid character of a repository name (ParseRepoName), so a
// scope can never be read as a name, nor a name as a scope.
const RepoScopeMarker = "@"

// Scope renders the ID as the segment that names the repository in storage:
// RepoScopeMarker followed by the ID. It is the one rendering used for the
// per-repository KV key scopes and the repository Git directory names, so
// that an ID-named key or directory never collides with a name-named one.
func (id RepoID) Scope() string { return RepoScopeMarker + string(id) }

// repoIDLen is the length of an ID of NewRepoID: 128 bits in hex.
const repoIDLen = 32

// NewRepoID generates an ID from 128 bits of cryptographic randomness.
func NewRepoID() RepoID {
	var raw [repoIDLen / 2]byte
	_, _ = rand.Read(raw[:])
	return RepoID(hex.EncodeToString(raw[:]))
}

// ParseRepoID accepts an ID in the form NewRepoID generates: 32 lowercase
// hexadecimal characters. Anything else matches ErrInvalid.
func ParseRepoID(s string) (RepoID, error) {
	if len(s) != repoIDLen || strings.ContainsFunc(s, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') }) {
		return "", fmt.Errorf("%w: repository ID %q", ErrInvalid, s)
	}
	return RepoID(s), nil
}

// Repo is the metadata ermite owns about a repository. Git-owned state (refs,
// HEAD) stays in Git.
type Repo struct {
	ID          RepoID `json:"-"`
	Name        RepoName
	Description string
	// Topics are the normalized topics (see NormalizeTopics); nil for none.
	Topics     []string
	Visibility Visibility
	CreatedAt  time.Time
	PushedAt   time.Time // zero until the first push
	ActiveAt   time.Time // latest push, merge request or issue activity
	// Settings are the merge settings; the stores always fill them in, with
	// the defaults for a repository that never stored any.
	Settings RepoSettings
	Archived bool
}

// Limits of the topics of a repository.
const (
	// MaxTopics is the largest number of topics of a repository.
	MaxTopics = 20
	// MaxTopicLen is the longest topic, in characters.
	MaxTopicLen = 50
)

// NormalizeTopics lowercases, validates, deduplicates and sorts topics. A
// topic is 1 to MaxTopicLen characters of a-z, 0-9 and "-", starting with a
// letter or a digit; there are at most MaxTopics of them once deduplicated.
// No topic gives nil. A broken rule gives an error matching ErrInvalid.
func NormalizeTopics(topics []string) ([]string, error) {
	var out []string
	for _, t := range topics {
		t = strings.ToLower(t)
		if !validTopic(t) {
			return nil, fmt.Errorf("%w: topic %q must be 1 to %d characters of a-z, 0-9 and -, starting with a letter or a digit", ErrInvalid, t, MaxTopicLen)
		}
		out = append(out, t)
	}
	slices.Sort(out)
	out = slices.Compact(out)
	if len(out) > MaxTopics {
		return nil, fmt.Errorf("%w: %d topics, at most %d", ErrInvalid, len(out), MaxTopics)
	}
	return out, nil
}

func validTopic(t string) bool {
	if t == "" || len(t) > MaxTopicLen {
		return false
	}
	for i := range len(t) {
		c := t[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '-' && i > 0:
		default:
			return false
		}
	}
	return true
}

// EffectiveSettings returns the repository settings, using defaults for an unset record.
func (r Repo) EffectiveSettings() RepoSettings {
	if r.Settings.IsZero() {
		return DefaultRepoSettings()
	}
	return r.Settings
}
