// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

// The hosts the refs of a spec may lead to.

package prepare

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	devicePrefix = regexp.MustCompile(`^(\\\\[.?]|\\\?\?)\\`)
	drivePath    = regexp.MustCompile(`^[a-z]:(\\|$)`)
)

// source is where a spec came from: the web hosts that served it or redirected to it, and the
// network share it lies on.
type source struct {
	hosts map[string]bool
	share string
}

// newSource is the source of a spec at loc, a path or URL, that was redirected to redirects.
func newSource(loc string, redirects []string) *source {
	s := &source{hosts: map[string]bool{}, share: shareOf(loc)}
	for _, at := range append([]string{loc}, redirects...) {
		if u, err := url.Parse(at); err == nil && u.Host != "" {
			s.add(u)
		}
	}
	return s
}

// add makes the host of u one of the source's. It allows every request, as the user named the spec.
func (s *source) add(u *url.URL) bool {
	s.hosts[hostKey(u)] = true
	return true
}

func (s *source) hasHost(u *url.URL) bool {
	return s.hosts[hostKey(u)]
}

// hasShare reports whether the file at loc lies on this machine or on the share of the spec.
func (s *source) hasShare(loc string) bool {
	share := shareOf(loc)
	return share == "" || share == s.share
}

// hostTransport asks allows before each request, redirects included. The first one goes to from.
type hostTransport struct {
	allows func(*url.URL) bool
	from   string
	next   http.RoundTripper
}

func (t *hostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.allows(req.URL) {
		return t.next.RoundTrip(req)
	}

	at := req.URL.Redacted()
	if req.Response != nil {
		at = t.from + " redirects to " + at
	}
	return nil, fmt.Errorf("%s: %w", at, ErrRemoteRef)
}

func anyHost(*url.URL) bool {
	return true
}

// hostKey is the scheme, host and port of u, with the default port written out.
func hostKey(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + net.JoinHostPort(lowerASCII(u.Hostname()), port)
}

// shareOf is the host and share of a Windows network path, or "" for a path on this machine. A
// device path that is neither a drive nor a share counts as a share of its own.
func shareOf(loc string) string {
	loc = lowerASCII(filepath.Clean(loc))
	rest, isShare := strings.CutPrefix(loc, `\\`)
	if device := devicePrefix.FindString(loc); device != "" {
		if rest = loc[len(device):]; drivePath.MatchString(rest) {
			return ""
		}
		if rest, isShare = strings.CutPrefix(rest, `unc\`); !isShare {
			return loc
		}
	}
	if !isShare {
		return ""
	}

	host, rest, _ := strings.Cut(rest, `\`)
	share, _, _ := strings.Cut(rest, `\`)
	return host + `\` + share
}

// lowerASCII leaves other letters alone: strings.ToLower makes two hosts the same that are not.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
