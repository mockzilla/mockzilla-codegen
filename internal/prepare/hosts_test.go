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

const needsFlag = ": refs to other web hosts need spec.allow-remote-refs: true in the config, or generate -allow-remote-refs"

// refFiles are what each of the places holds. {home}, {other}, {third} and
// {dir} stand for the places.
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
	"hops.yaml":      "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: './to-home/to-other/pet.yaml'}\n",
	"overlay.yaml":   "overlay: 1.0.0\ninfo: {title: o, version: '1'}\nactions:\n  - target: $.components.schemas.Pet\n    update: {x-go-name: Animal}\n",
	"disk.yaml":      "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: 'file://{dir}/pet.yaml'}\n",
}

// bareTransport leaves out the request of a response, as a transport may.
type bareTransport struct{}

func (bareTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if resp != nil {
		resp.Request = nil
	}
	return resp, err
}

// places are three web hosts and a folder that hold refFiles. A path under /to-home, /to-other or
// /to-third redirects to that host.
type places struct {
	home      string
	other     string
	third     string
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
	third := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(third.Close)
	p.home, p.other, p.third = home.URL, other.URL, third.URL

	for name, text := range refFiles {
		require.NoError(t, os.WriteFile(filepath.Join(p.dir, name), []byte(p.fill(text)), 0o600))
	}
	return p
}

func (p *places) fill(s string) string {
	return strings.NewReplacer("{home}", p.home, "{other}", p.other, "{third}", p.third, "{dir}", p.dir).Replace(s)
}

func (p *places) serve(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if to, rest, ok := strings.Cut(name, "/"); ok {
		http.Redirect(w, r, map[string]string{"to-home": p.home, "to-other": p.other, "to-third": p.third}[to]+"/"+rest, http.StatusFound)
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
		name      string
		path      string
		isMemory  bool
		redirects []string
		wantErr   string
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
		{
			name:    "Redirect to another host on the second hop",
			path:    "{home}/hops.yaml",
			wantErr: "{home}/hops.yaml:4:17: load referenced file: {home}/to-home/to-other/pet.yaml redirects to {other}/pet.yaml" + needsFlag,
		},
		{name: "Host the spec itself was redirected to", path: "{home}/to-other/other.yaml"},
		{name: "Host in the middle of the spec's own redirects", path: "{home}/to-other/to-third/other.yaml"},
		{name: "Relative ref that takes the spec's own redirects", path: "{home}/to-other/to-third/near.yaml"},
		{name: "Host the spec itself was redirected from", path: "{home}/to-other/home.yaml"},
		{name: "Spec in memory with the URL it came from", path: "{home}/home.yaml", isMemory: true},
		{name: "Spec in memory with its redirects", path: "{home}/other.yaml", isMemory: true, redirects: []string{"{third}/a.yaml", "{other}/b.yaml"}},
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
			for _, at := range tt.redirects {
				in.Redirects = append(in.Redirects, p.fill(at))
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

// A name with backslashes is a plain file name outside Windows, so the share is a file here.
func TestRunNetworkShare(t *testing.T) {
	t.Chdir(t.TempDir())
	const pet = `\\nas\specs\pet.yaml`
	const folder = `\\nas\specs\api`
	require.NoError(t, os.Mkdir(folder, 0o700))
	for _, name := range []string{pet, filepath.Join(folder, "pet.yaml")} {
		require.NoError(t, os.WriteFile(name, []byte("type: string\n"), 0o600))
	}

	tests := []struct {
		name    string
		ref     string
		path    string
		cfg     string
		dir     string
		wantErr string
	}{
		{name: "Refused", ref: pet, cfg: "{}", wantErr: ":4:17: load referenced file: " + pet + needsFlag},
		{name: "Refused when percent-encoded", ref: "%5C%5Cnas%5Cspecs%5Cpet.yaml", cfg: "{}", wantErr: ":4:17: load referenced file: " + pet + needsFlag},
		{name: "Refused for a spec on another share", ref: pet, path: `\\nas\docs\openapi.yaml`, cfg: "{}", wantErr: `\\nas\docs\openapi.yaml:4:17: load referenced file: ` + pet + needsFlag},
		{name: "Allowed by the config", ref: pet, cfg: "spec: {allow-remote-refs: true}\n"},
		{name: "Allowed for a spec on the same share", ref: pet, path: `\\NAS\specs\openapi.yaml`, cfg: "{}"},
		{name: "Allowed for a config on the same share", ref: "./pet.yaml", cfg: "{}", dir: folder},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: '" + tt.ref + "'}\n"

			_, err := Run(context.Background(), libopenapi.New(), Input{Spec: []byte(spec), Path: tt.path, Config: parseConfig(t, tt.cfg, tt.dir)})

			if tt.wantErr != "" {
				require.ErrorIs(t, err, ErrRemoteRef)
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRunMasksPasswords(t *testing.T) {
	t.Parallel()

	spec := "openapi: 3.1.0\ncomponents:\n  schemas:\n    Pet: {$ref: 'https://user:secret@example.com/pet.yaml'}\n"

	_, err := Run(context.Background(), libopenapi.New(), Input{Spec: []byte(spec), Config: parseConfig(t, "{}", "")})

	require.EqualError(t, err, ":4:17: load referenced file: https://user:xxxxx@example.com/pet.yaml"+needsFlag)
}

func TestRunOverlayFromAnyHost(t *testing.T) {
	t.Parallel()

	p := newPlaces(t)
	cfg := parseConfig(t, p.fill("spec: {path: '{dir}/near.yaml', overlays: ['{home}/to-other/overlay.yaml']}\n"), "")

	out, err := Run(context.Background(), libopenapi.New(), Input{Config: cfg})

	require.NoError(t, err)
	assert.Contains(t, string(out.Bytes), "x-go-name: Animal")
}

func TestRunWithBareTransport(t *testing.T) {
	before := http.DefaultClient.Transport
	http.DefaultClient.Transport = bareTransport{}
	t.Cleanup(func() { http.DefaultClient.Transport = before })
	p := newPlaces(t)

	_, err := Run(context.Background(), libopenapi.New(), Input{Path: p.fill("{home}/to-other/other.yaml"), Config: parseConfig(t, "{}", "")})
	require.NoError(t, err)

	_, err = Run(context.Background(), libopenapi.New(), Input{Path: p.fill("{home}/redirects.yaml"), Config: parseConfig(t, "{}", "")})
	require.EqualError(t, err, p.fill("{home}/redirects.yaml:4:17: load referenced file: {home}/to-other/pet.yaml redirects to {other}/pet.yaml"+needsFlag))
}

func TestNewSource(t *testing.T) {
	t.Parallel()

	got := newSource("https://Example.com/openapi.yaml", []string{"http://example.com/%zz", "specs/openapi.yaml", "http://[::1]:8080/openapi.yaml"})

	assert.Equal(t, &source{hosts: map[string]bool{"https://example.com:443": true, "http://[::1]:8080": true}}, got)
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
		"https://example.\u0130o/a.yaml":         "https://example.\u0130o:443",
		"https://e%FFxample.com/a.yaml":          "https://e\xffxample.com:443",
	}
	for loc, want := range tests {
		u, err := url.Parse(loc)
		require.NoError(t, err)
		assert.Equal(t, want, hostKey(u), loc)
	}
}

func TestShareOf(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"":                                  "",
		"openapi.yaml":                      "",
		"/work/openapi.yaml":                "",
		`C:\work\openapi.yaml`:              "",
		`\work\openapi.yaml`:                "",
		`\\NAS\Specs\pet.yaml`:              `nas\specs`,
		`\\nas\specs`:                       `nas\specs`,
		`\\nas`:                             `nas\`,
		`\\?\UNC\nas\specs\pet.yaml`:        `nas\specs`,
		`\\.\unc\nas\specs\pet.yaml`:        `nas\specs`,
		`\??\UNC\nas\specs\pet.yaml`:        `nas\specs`,
		`\\?\C:\work\openapi.yaml`:          "",
		`\\.\c:`:                            "",
		`\\?\GLOBALROOT\Device\Mup\nas\pet`: `\\?\globalroot\device\mup\nas\pet`,
		`\\?\C:.\pet.yaml`:                  `\\?\c:.\pet.yaml`,
		"https://example.com/openapi.yaml":  "",
	}
	for loc, want := range tests {
		assert.Equal(t, want, shareOf(loc), loc)
	}
}
