// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

package prepare

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mockzilla/mockzilla-codegen/internal/bundle"
	"github.com/mockzilla/mockzilla-codegen/internal/provider/libopenapi"
)

const needsFlag = ": refs to other web hosts need -allow-remote-refs, or spec.allow-remote-refs: true in the config"

// refFiles are what each of the places holds. {home}, {other} and {dir} stand for the places.
var refFiles = map[string]string{
	"tag.yaml":       "type: string\n",
	"pet.yaml":       "type: object\nproperties:\n  tag: {$ref: ./tag.yaml}\n",
	"far.yaml":       "type: object\nproperties:\n  tag: {$ref: '{other}/tag.yaml'}\n",
	"kinds.yaml":     "type: object\ndiscriminator:\n  propertyName: kind\n  mapping: {tag: '{other}/tag.yaml'}\n",
	"near.yaml":      "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: ./pet.yaml}\n",
	"home.yaml":      "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: '{home}/pet.yaml'}\n",
	"other.yaml":     "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: '{other}/pet.yaml'}\n",
	"nested.yaml":    "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: ./far.yaml}\n",
	"mapping.yaml":   "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: ./kinds.yaml}\n",
	"redirects.yaml": "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: './to-other/pet.yaml'}\n",
	"renamed.yaml":   "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: './to-home/pet.yaml'}\n",
	"disk.yaml":      "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: 'file://{dir}/pet.yaml'}\n",
}

// places are two web hosts and a folder that hold refFiles. A path under /to-home or /to-other
// redirects to that host.
type places struct {
	home      string
	other     string
	dir       string
	otherHits atomic.Int32
}

func newPlaces(t *testing.T) *places {
	t.Helper()

	p := &places{dir: t.TempDir()}
	home := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(home.Close)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.otherHits.Add(1)
		p.serve(w, r)
	}))
	t.Cleanup(other.Close)
	p.home, p.other = home.URL, other.URL

	for name, text := range refFiles {
		require.NoError(t, os.WriteFile(filepath.Join(p.dir, name), []byte(p.fill(text)), 0o600))
	}
	return p
}

func (p *places) fill(s string) string {
	return strings.NewReplacer("{home}", p.home, "{other}", p.other, "{dir}", p.dir).Replace(s)
}

func (p *places) serve(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if to, rest, ok := strings.Cut(name, "/"); ok {
		http.Redirect(w, r, map[string]string{"to-home": p.home, "to-other": p.other}[to]+"/"+rest, http.StatusFound)
		return
	}

	text, ok := refFiles[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(p.fill(text)))
}

func TestRunRefHosts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		path     string
		isMemory bool
		wantErr  string
	}{
		{name: "File on disk", path: "{dir}/near.yaml"},
		{name: "Spec on disk to the web", path: "{dir}/other.yaml", wantErr: "{dir}/other.yaml:4:17: load referenced file: {other}/pet.yaml" + needsFlag},
		{name: "File next to a spec on disk to the web", path: "{dir}/nested.yaml", wantErr: "{dir}/far.yaml:3:15: load referenced file: {other}/tag.yaml" + needsFlag},
		{name: "Same host, relative", path: "{home}/near.yaml"},
		{name: "Same host, absolute", path: "{home}/home.yaml"},
		{name: "Same host after a redirect", path: "{home}/renamed.yaml"},
		{name: "Other host", path: "{home}/other.yaml", wantErr: "{home}/other.yaml:4:17: load referenced file: {other}/pet.yaml" + needsFlag},
		{name: "Other host in a file of the same host", path: "{home}/nested.yaml", wantErr: "{home}/far.yaml:3:15: load referenced file: {other}/tag.yaml" + needsFlag},
		{name: "Other host in a discriminator mapping", path: "{home}/mapping.yaml", wantErr: "{home}/kinds.yaml:4:18: load referenced file: {other}/tag.yaml" + needsFlag},
		{
			name:    "Redirect to another host",
			path:    "{home}/redirects.yaml",
			wantErr: "{home}/redirects.yaml:4:17: load referenced file: {home}/to-other/pet.yaml redirects to {other}/pet.yaml" + needsFlag,
		},
		{name: "Host the spec itself was redirected to", path: "{home}/to-other/other.yaml"},
		{name: "Host the spec itself was redirected from", path: "{home}/to-other/home.yaml"},
		{name: "Spec in memory with the URL it came from", path: "{home}/home.yaml", isMemory: true},
		{
			name:     "Spec in memory with the URL it came from, other host",
			path:     "{home}/other.yaml",
			isMemory: true,
			wantErr:  "{home}/other.yaml:4:17: load referenced file: {other}/pet.yaml" + needsFlag,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := newPlaces(t)
			in := Input{Path: p.fill(tt.path), Config: parseConfig(t, "{}", "")}
			if tt.isMemory {
				in.Spec = []byte(p.fill(refFiles[filepath.Base(tt.path)]))
			}

			_, err := Run(context.Background(), libopenapi.New(), in)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrRemoteRef)
				require.EqualError(t, err, p.fill(tt.wantErr))
				assert.Zero(t, p.otherHits.Load(), "requests to the other host")
			}

			in.Config = parseConfig(t, "spec: {allow-remote-refs: true}\n", "")
			_, err = Run(context.Background(), libopenapi.New(), in)
			require.NoError(t, err)
		})
	}
}

func TestRunWebSpecRefersToDisk(t *testing.T) {
	t.Parallel()

	for _, cfg := range []string{"{}", "spec: {allow-remote-refs: true}\n"} {
		p := newPlaces(t)

		_, err := Run(context.Background(), libopenapi.New(), Input{Path: p.fill("{home}/disk.yaml"), Config: parseConfig(t, cfg, "")})

		require.ErrorIs(t, err, bundle.ErrNotWeb)
		assert.EqualError(t, err, p.fill("{home}/disk.yaml:4:17: load referenced file: file://{dir}/pet.yaml: a file from the web can refer to web addresses only"))
	}
}

func TestHostClient(t *testing.T) {
	t.Parallel()

	got := hostClient("https://Example.com/openapi.yaml", "", "specs/openapi.yaml", "http://example.com/%zz", "http://[::1]:8080/openapi.yaml").Transport

	assert.Equal(t, &hostTransport{
		allowed: map[string]bool{"https://example.com:443": true, "http://[::1]:8080": true},
		next:    http.DefaultTransport,
	}, got)
}

func TestHostKey(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"http://example.com/a.yaml":              "http://example.com:80",
		"https://example.com/a.yaml":             "https://example.com:443",
		"https://example.com:443":                "https://example.com:443",
		"HTTPS://EXAMPLE.com:8443/":              "https://example.com:8443",
		"https://user:secret@example.com/a.yaml": "https://example.com:443",
		"https://example.com@example.org/a.yaml": "https://example.org:443",
	}
	for loc, want := range tests {
		u, err := url.Parse(loc)
		require.NoError(t, err)
		assert.Equal(t, want, hostKey(u), loc)
	}
}
