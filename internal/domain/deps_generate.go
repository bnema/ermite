// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"fmt"
	"path"
	"strings"
	"unicode/utf8"
)

// DependencyGenerate configures a repository's dependency generator. Report
// validation must exclude protected Git paths and symlinks regardless of what
// the globs match.
type DependencyGenerate struct {
	Command string
	Paths   []string
}

// Validate checks a configured generator, not the empty command used to clear it.
func (g DependencyGenerate) Validate() error {
	const maxCommand = 1024
	const maxPaths = 32
	if len(g.Command) == 0 || len(g.Command) > maxCommand || !utf8.ValidString(g.Command) || strings.ContainsRune(g.Command, 0) {
		return fmt.Errorf("%w: generator command must be nonempty UTF-8 without NUL and at most %d bytes", ErrInvalid, maxCommand)
	}
	if len(g.Paths) == 0 || len(g.Paths) > maxPaths {
		return fmt.Errorf("%w: provide 1–%d generator path globs", ErrInvalid, maxPaths)
	}
	for i, glob := range g.Paths {
		if !validGenerateGlob(glob) {
			return fmt.Errorf("%w: invalid generator path glob %d (use a relative glob of 1–200 characters)", ErrInvalid, i+1)
		}
	}
	return nil
}

func validGenerateGlob(glob string) bool {
	if !IsAddressablePath(glob) || utf8.RuneCountInString(glob) > 200 || strings.ContainsAny(glob, `[]\`) {
		return false
	}
	for segment := range strings.SplitSeq(glob, "/") {
		if segment != "**" && strings.Contains(segment, "**") {
			return false
		}
	}
	return true
}

// Allows reports whether a path matches a configured glob and is not reserved
// for dependency update validation.
func (g *DependencyGenerate) Allows(p TreePath) bool {
	if g == nil || p.IsRoot() || ProtectedDepsPath(p) {
		return false
	}
	switch path.Base(p.String()) {
	case "go.mod", "go.sum", "package.json", "package-lock.json", "npm-shrinkwrap.json", "pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb":
		return false
	}
	segments := strings.Split(p.String(), "/")
	for _, glob := range g.Paths {
		if validGenerateGlob(glob) && matchGenerateGlob(strings.Split(glob, "/"), segments) {
			return true
		}
	}
	return false
}

// ProtectedDepsPath reports paths no runner report may change.
func ProtectedDepsPath(p TreePath) bool {
	for segment := range strings.SplitSeq(p.String(), "/") {
		switch strings.ToLower(segment) {
		case ".git", ".github", ".gitmodules", ".gitattributes":
			return true
		}
	}
	return false
}

func matchGenerateGlob(pattern, segments []string) bool {
	// reachable[i] means the pattern consumed exactly i path segments.
	reachable := make([]bool, len(segments)+1)
	reachable[0] = true
	for _, part := range pattern {
		if part == "**" {
			for i := range segments {
				reachable[i+1] = reachable[i+1] || reachable[i]
			}
			continue
		}
		for i := len(segments) - 1; i >= 0; i-- {
			reachable[i+1] = reachable[i] && matchGenerateSegment(part, segments[i])
		}
		reachable[0] = false
	}
	return reachable[len(segments)]
}

// matchGenerateSegment matches a single validated pattern segment. Each
// wildcard consumes whole runes, including when a star precedes a question mark.
func matchGenerateSegment(pattern, segment string) bool {
	runes := []rune(segment)
	reachable := make([]bool, len(runes)+1)
	reachable[0] = true
	for _, token := range pattern {
		if token == '*' {
			for i := range runes {
				reachable[i+1] = reachable[i+1] || reachable[i]
			}
			continue
		}
		for i := len(runes) - 1; i >= 0; i-- {
			reachable[i+1] = reachable[i] && (token == '?' || token == runes[i])
		}
		reachable[0] = false
	}
	return reachable[len(runes)]
}
