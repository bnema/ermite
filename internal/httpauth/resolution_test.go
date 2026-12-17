// SPDX-License-Identifier: AGPL-3.0-or-later

package httpauth_test

import (
	"context"
	"errors"
	"testing"

	"bnema.dev/ermite/internal/httpauth"
	"github.com/stretchr/testify/assert"
)

func TestCachedResolutionMatchesKindSecretAndType(t *testing.T) {
	authErr := errors.New("authentication error")
	for _, tc := range []struct {
		name, secret   string
		kind           httpauth.Kind
		wrongType, hit bool
	}{
		{"different secret", "other", httpauth.Token, false, false},
		{"different kind", "secret", httpauth.Session, false, false},
		{"different result type", "secret", httpauth.Token, true, false},
		{"cached error", "secret", httpauth.Token, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := httpauth.WithResolution(t.Context(), httpauth.Token, "secret", "cached", authErr)
			if tc.wrongType {
				ctx = httpauth.WithResolution(t.Context(), httpauth.Token, "secret", 42, authErr)
			}
			_, _, found := httpauth.Cached[string](ctx, tc.kind, tc.secret)
			assert.Equal(t, tc.hit, found)
			calls := 0
			got, err := httpauth.Resolve(ctx, tc.kind, tc.secret, func(context.Context, string) (string, error) { calls++; return "fresh", nil })
			if tc.hit {
				assert.Equal(t, "cached", got)
				assert.ErrorIs(t, err, authErr)
				assert.Zero(t, calls)
			} else {
				assert.Equal(t, "fresh", got)
				assert.NoError(t, err)
				assert.Equal(t, 1, calls)
			}
		})
	}
}
