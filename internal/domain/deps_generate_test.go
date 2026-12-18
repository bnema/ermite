// SPDX-License-Identifier: AGPL-3.0-or-later

package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDependencyGenerateValidate(t *testing.T) {
	paths := []string{"**/*_templ.go", "assets/icon?.png", "docs/release..notes", ".hidden/output"}
	for _, tc := range []struct {
		name, command string
		paths         []string
		valid         bool
	}{
		{"valid", "make generate", paths, true},
		{"maximum command", strings.Repeat("x", 1024), paths, true},
		{"command too long in bytes", strings.Repeat("é", 513), paths, false},
		{"empty command", "", paths, false},
		{"NUL in command", "a\x00b", paths, false},
		{"missing paths", "make", nil, false},
		{"maximum paths", "make", strings.Split(strings.Repeat("a/?,", 31)+"a/?", ","), true},
		{"too many paths", "make", make([]string, 33), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := (DependencyGenerate{Command: tc.command, Paths: tc.paths}).Validate()
			if tc.valid {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrInvalid)
			}
		})
	}
}

func TestDependencyGenerateGlobSyntax(t *testing.T) {
	for _, glob := range []string{"", "/absolute", "a/../x", "./x", "a/./x", "a//x", "a/", "a/[xy]", `a/\*`, "a/**.go", "a/***/x", "a\x00b", "a\xffb", strings.Repeat("é", 201)} {
		t.Run(glob, func(t *testing.T) {
			require.ErrorIs(t, (DependencyGenerate{Command: "make", Paths: []string{glob}}).Validate(), ErrInvalid)
		})
	}
	require.NoError(t, (DependencyGenerate{Command: "make", Paths: []string{strings.Repeat("é", 200)}}).Validate())
}

func TestDependencyGenerateMatchesFullPath(t *testing.T) {
	for _, c := range []struct {
		glob, file string
		want       bool
	}{
		{"**/x.go", "x.go", true}, {"**/x.go", "a/b/x.go", true},
		{"a/**/x.go", "a/x.go", true}, {"a/**", "a/x.go", true},
		{"assets/icon?.png", "assets/icon界.png", true}, {"assets/icon?.png", "assets/iconé界.png", false},
		{"*??.go", "界.go", false}, {"*??.go", "界é.go", true}, {"*??.go", "界é😀.go", true},
		{"*???.go", "😀.go", false}, {"*???.go", "😀界é.go", true},
		{"docs/*.md", "docs/deep/a.md", false}, {"docs/*.md", "prefix/docs/a.md", false},
		{"docs/*.md", "docs/a.md.bak", false}, {"docs/*.md", "Docs/a.md", false},
	} {
		t.Run(c.glob+":"+c.file, func(t *testing.T) {
			p, err := ParseTreePath(c.file)
			require.NoError(t, err)
			require.Equal(t, c.want, (&DependencyGenerate{Paths: []string{c.glob}}).Allows(p))
		})
	}
}

func TestDependencyGenerateExcludesGitMetadata(t *testing.T) {
	for _, file := range []string{".gitmodules", ".gitattributes", "out/.GitModules", "out/deep/.GITATTRIBUTES", "out/.gitmodules/file", "out/.gitattributes/file"} {
		t.Run(file, func(t *testing.T) {
			p, err := ParseTreePath(file)
			require.NoError(t, err)
			require.False(t, (&DependencyGenerate{Paths: []string{"**"}}).Allows(p))
		})
	}
	p, err := ParseTreePath("out/.gitattributes.example")
	require.NoError(t, err)
	require.True(t, (&DependencyGenerate{Paths: []string{"**"}}).Allows(p))
}
