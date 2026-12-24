// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

// The web hosts the refs of a spec may lead to.

package prepare

import (
	"cmp"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// hostTransport sends requests to the allowed hosts only, those a redirect causes included.
type hostTransport struct {
	allowed map[string]bool
	next    http.RoundTripper
}

func (t *hostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.allowed[hostKey(req.URL)] {
		return t.next.RoundTrip(req)
	}

	at := req.URL.Redacted()
	if req.Response != nil {
		at = req.Response.Request.URL.Redacted() + " redirects to " + at
	}
	return nil, fmt.Errorf("%s: %w", at, ErrRemoteRef)
}

// hostClient is http.DefaultClient for the hosts of the URLs in locs. File paths allow no host.
func hostClient(locs ...string) *http.Client {
	allowed := make(map[string]bool, len(locs))
	for _, loc := range locs {
		if u, err := url.Parse(loc); err == nil && u.Host != "" {
			allowed[hostKey(u)] = true
		}
	}

	client := *http.DefaultClient
	client.Transport = &hostTransport{allowed: allowed, next: cmp.Or(client.Transport, http.DefaultTransport)}
	return &client
}

// hostKey is the scheme, host and port of u, with the default port written out.
func hostKey(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}
