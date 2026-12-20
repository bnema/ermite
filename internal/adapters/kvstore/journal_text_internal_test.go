// SPDX-License-Identifier: AGPL-3.0-or-later

package kvstore

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"bnema.dev/ermite/internal/domain"
)

// The texts of an entry are cut to MaxJournalTextBytes at a character
// boundary when it is stored.
func TestJournalEntryTextsAreBounded(t *testing.T) {
	limit := domain.MaxJournalTextBytes
	long := strings.Repeat("a", limit-1) + "é" + "tail" // é straddles the bound
	val, err := encodeJournalEntry(domain.JournalEntry{
		At: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), Repo: mustRepoName(t, "proj"), Kind: domain.JournalDefaultBranchPush,
		Summary: long, Actor: long, Ref: long, Title: long,
	})
	require.NoError(t, err)
	e, err := decodeJournalEntry(val)
	require.NoError(t, err)
	want := strings.Repeat("a", limit-1)
	for _, got := range []string{e.Summary, e.Actor, e.Ref, e.Title} {
		assert.Equal(t, want, got)
	}
	short := "petit résumé"
	assert.Equal(t, short, journalText(short))
	assert.Equal(t, strings.Repeat("é", limit/2), journalText(strings.Repeat("é", limit)), "two-byte characters, cut at a boundary")
}
