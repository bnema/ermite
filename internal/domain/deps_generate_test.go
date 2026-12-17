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
