// SPDX-License-Identifier: AGPL-3.0-or-later

package web

import (
	"net/http"
	"time"
)

// shortBodyReadTimeout bounds how long a client may take to send a small form
// or JSON request body on a server without a global ReadTimeout.
const shortBodyReadTimeout = 30 * time.Second

// armShortBodyDeadline sets a bounded read deadline on w for reading the
// request body and returns a cleanup function that clears it.
func armShortBodyDeadline(w http.ResponseWriter) func() {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(shortBodyReadTimeout)); err != nil {
		return func() {}
	}
	return func() {
		_ = rc.SetReadDeadline(time.Time{})
	}
}
