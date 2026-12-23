// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

package codegen

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mockzilla/mockzilla-codegen/internal/diag"
	"github.com/mockzilla/mockzilla-codegen/internal/gen/models"
	"github.com/mockzilla/mockzilla-codegen/internal/gocode"
	"github.com/mockzilla/mockzilla-codegen/internal/gomodel"
	"github.com/mockzilla/mockzilla-codegen/internal/layout"
	"github.com/mockzilla/mockzilla-codegen/internal/prepare"
	"github.com/mockzilla/mockzilla-codegen/internal/provider"
	"github.com/mockzilla/mockzilla-codegen/internal/provider/libopenapi"
	"github.com/mockzilla/mockzilla-codegen/internal/render"
	"github.com/mockzilla/mockzilla-codegen/internal/spec"
	"github.com/mockzilla/mockzilla-codegen/pkg/config"
)

const petSpec = `openapi: 3.1.0
info: {title: pets, version: "1"}
paths: {}
components:
  schemas:
    Pet:
      type: object
      properties:
        name: {type: string}
`

// hostSpec has an x-go-type of every form that names a package without an x-go-type-import, on
// properties and on a component.
const hostSpec = `openapi: 3.1.0
info: {title: hosts, version: "1"}
paths: {}
components:
  schemas:
    Host:
      type: object
      properties:
        home: {type: string, x-go-type: url.URL}
        mirrors: {type: array, x-go-type: '[]url.URL'}
        owner: {type: string, x-go-type: tn.ID}
        query: {$ref: '#/components/schemas/Query'}
    Query: {type: string, x-go-type: url.Values}
`

// specTextConfig writes every part, unformatted so that broken code reaches the test.
const specTextConfig = `package: pets
output: {module: example.com/pets, format: false}
models: {error-mapping: {Problem: detail}}
server:
  framework: chi
  validation: {request: true, response: true}
  scaffold: {service: ./service.go, middleware: ./middleware.go, main: ./cmd/pets/main.go}
client: {with-response: true, streaming: true}
mcp: {}
`

var errParse = errors.New("parse failed")

// failingParse reads specs like the real provider but fails to parse them.
type failingParse struct {
	provider.Provider
}

func (failingParse) Parse(context.Context, []byte, provider.ParseOptions) (*spec.Document, []diag.Diagnostic, error) {
	return nil, nil, errParse
}

// examples returns the config files of the golden examples, at any depth below examples/.
func examples(t *testing.T) []string {
	t.Helper()

	var paths []string
	root := filepath.Join("..", "..", "examples")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == "stash":
			return filepath.SkipDir
		case d.Name() == "codegen.yaml":
			paths = append(paths, path)
		}
		return nil
	})
	require.NoError(t, err)
	require.NotEmpty(t, paths)
	return paths
}

// staleFiles lists the Go files below dir that open with header and that res no longer writes.
func staleFiles(t *testing.T, dir, header string, res *Result) []string {
	t.Helper()

	written := map[string]bool{}
	for _, f := range res.Files {
		written[f.Path] = true
	}
	first, _, _ := strings.Cut(header, "\n")
	abs, absErr := filepath.Abs(dir)
	require.NoError(t, absErr)
	var stale []string
	err := filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".go" || written[path] {
			return err
		}
		data, err := os.ReadFile(path)
		if bytes.HasPrefix(data, []byte("// "+first+"\n")) {
			stale = append(stale, path)
		}
		return err
	})
	require.NoError(t, err)
	return stale
}

// exampleName is the path of an example inside examples/.
func exampleName(path string) string {
	rel, _ := filepath.Rel(filepath.Join("..", "..", "examples"), filepath.Dir(path))
	return filepath.ToSlash(rel)
}

// importLines lists the import lines of every file of res, by its folder and name.
func importLines(t *testing.T, res *Result) map[string][]string {
	t.Helper()

	out := make(map[string][]string, len(res.Files))
	for _, f := range res.Files {
		parsed, err := parser.ParseFile(token.NewFileSet(), "", f.Content, parser.ImportsOnly)
		require.NoError(t, err)

		var lines []string
		for _, imp := range parsed.Imports {
			line := imp.Path.Value
			if imp.Name != nil {
				line = imp.Name.Name + " " + line
			}
			lines = append(lines, line)
		}
		out[filepath.Base(filepath.Dir(f.Path))+"/"+filepath.Base(f.Path)] = lines
	}
	return out
}

// TestExamples compares every example with a fresh run. UPDATE=1 writes the run instead.
func TestExamples(t *testing.T) {
	t.Parallel()

	for _, path := range examples(t) {
		t.Run(exampleName(path), func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Load(path)
			require.NoError(t, err)
			res, err := Generate(context.Background(), cfg)
			require.NoError(t, err)

			stale := staleFiles(t, filepath.Dir(path), cfg.Header, res)
			if os.Getenv("UPDATE") != "" {
				for i := range res.Files {
					res.Files[i].IsOverwritten = true
				}
				_, err = Write(res, WriteOptions{})
				require.NoError(t, err)
				for _, f := range stale {
					require.NoError(t, os.Remove(f))
				}
				return
			}
			for _, f := range res.Files {
				want, readErr := os.ReadFile(f.Path)
				require.NoError(t, readErr, "run make examples")
				assert.Equal(t, string(want), string(f.Content), f.Path)
			}
			assert.Empty(t, stale, "no longer generated, run make examples")
		})
	}
}

func TestExamplesAreDeterministic(t *testing.T) {
	t.Parallel()

	for _, path := range examples(t) {
		t.Run(exampleName(path), func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Load(path)
			require.NoError(t, err)

			var first *Result
			for range 3 {
				res, genErr := Generate(context.Background(), cfg)
				require.NoError(t, genErr)
				if first == nil {
					first = res
					continue
				}
				assert.Equal(t, first, res)
			}
		})
	}
}

func TestGenerate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cfg, err := config.Parse([]byte("package: pets\noutput: {file: ./api/gen.go, format: false}\n"), dir)
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(petSpec)))

	require.NoError(t, err)
	assert.Equal(t, &Result{
		Files: []File{{
			Path:    filepath.Join(dir, "api", "gen.go"),
			Package: "pets",
			Parts:   []string{"models.types", "models.enums", "models.unions", "models.params", "models.bodies", "models.responses"},
			Content: []byte("// Code generated by mockzilla-codegen. DO NOT EDIT.\n\npackage pets\n\ntype Pet struct {\n" +
				"\tName *string `json:\"name,omitempty\"`\n}\n"),
		}},
		Diagnostics: []Diagnostic{{
			Severity: SeverityInfo,
			Code:     "prune-skipped",
			Line:     1,
			Col:      1,
			Message:  "the spec has no operations, so nothing is pruned",
		}},
	}, res)
}

func TestGenerateKeepsSpecTextOutOfTheCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		text string
	}{
		{name: "Line break", text: "x\nfunc planted() {}\n//"},
		{name: "Windows line break", text: "x\r\nfunc planted() {}\r\n//"},
		{name: "Carriage return", text: "x\rfunc planted() {}\r//"},
		{name: "Line separator", text: "x\u2028func planted() {}\u2028//"},
		{name: "Paragraph separator", text: "x\u2029func planted() {}\u2029//"},
		{name: "Semicolon", text: "x; var planted = 1; //"},
		{name: "Double quote", text: "x\"+planted()+\""},
		{name: "Double quote and a line break", text: "x\"\nfunc planted() {}\nvar _ = \""},
		{name: "Backquote", text: "x`+planted()+`"},
		{name: "Backquote and a line break", text: "x`\nfunc planted() {}\nvar _ = `"},
		{name: "Backslash", text: `x\.`},
		{name: "Go directive", text: "x\n//go:generate planted\n"},
		{name: "Block comment", text: "x*/func planted() {}/*"},
	}
	data, err := os.ReadFile(filepath.Join("testdata", "spec-text.yaml"))
	require.NoError(t, err)
	want := declarations(t, string(data), "x")

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, want, declarations(t, string(data), tc.text))
		})
	}
}

func TestGenerateScaffolds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		overwrite   string
		isOverwrite bool
	}{
		{name: "Scaffold kept once written"},
		{name: "Scaffold the config overwrites", overwrite: ", overwrite: true", isOverwrite: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Parse([]byte("package: pets\nserver: {framework: chi, scaffold: {service: ./service.go"+tc.overwrite+"}}\n"), t.TempDir())
			require.NoError(t, err)

			res, err := Generate(context.Background(), cfg, WithSpec([]byte(petSpec)))

			require.NoError(t, err)
			var overwritten []bool
			for _, f := range res.Files {
				overwritten = append(overwritten, f.IsOverwritten)
			}
			assert.Equal(t, []bool{false, tc.isOverwrite}, overwritten, "only the scaffold follows the config")
			assert.Equal(t, FileScaffold, res.Files[1].Kind)
		})
	}
}

func TestGenerateErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     string
		edit    func(cfg *config.Config)
		setup   func(t *testing.T, dir string)
		opts    []Option
		wantErr error
		wantMsg string
	}{
		{
			name:    "Invalid config",
			edit:    func(cfg *config.Config) { cfg.Models.IntType = "int8" },
			wantErr: config.ErrInvalid,
		},
		{
			name:    "No spec",
			wantErr: prepare.ErrNoSpec,
		},
		{
			name:    "Spec that does not parse",
			opts:    []Option{withProvider(failingParse{Provider: libopenapi.New()})},
			wantErr: errParse,
		},
		{
			name: "Unreadable go.mod",
			setup: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.Mkdir(filepath.Join(dir, "go.mod"), 0o750))
			},
			wantErr: layout.ErrModule,
		},
		{
			name:    "Selector that matches no part",
			cfg:     "output: {files: {./server.go: [server]}}\n",
			wantErr: layout.ErrUnknownSelector,
		},
		{
			name:    "Model parts in two folders",
			cfg:     "output: {module: example.com/work, files: {./models/models.go: [models.types]}}\n",
			wantErr: layout.ErrSplitParts,
			wantMsg: "parts that belong together are in different folders: models.enums and models.types can refer to each other's types, " +
				"so ./gen.go must be in the folder of ./models/models.go",
		},
		{
			name:    "Service and client of one name in one package",
			cfg:     "server: {framework: chi, name: Pets}\nclient: {name: Pets}\n",
			wantErr: ErrNameClash,
			wantMsg: `name declared twice: server.name and client.name are both "Pets", so package api declares PetsInterface twice; name one of them differently`,
		},
		{
			name:    "Template override of an unknown block",
			cfg:     "templates: {models.struct: x}\n",
			wantErr: config.ErrInvalid,
			wantMsg: "invalid config: templates.models.struct: unknown block; the blocks are client.interface-header, " +
				"server.request-options-extra, server.response-data-extra, server.router-extra, server.scaffold.service-fields, " +
				"server.scaffold.service-method, server.service-header",
		},
		{
			name:    "Template override of a client block without a client",
			cfg:     "templates: {client.interface-header: x}\n",
			wantErr: config.ErrInvalid,
			wantMsg: "invalid config: templates.client.interface-header: needs a client block",
		},
		{
			name:    "Template override of a server block without a server",
			cfg:     "templates: {server.service-header: x}\n",
			wantErr: config.ErrInvalid,
			wantMsg: "invalid config: templates.server.service-header: needs a server block",
		},
		{
			name:    "Template override of a scaffold block without a server",
			cfg:     "templates: {server.scaffold.service-method: x}\n",
			wantErr: config.ErrInvalid,
			wantMsg: "invalid config: templates.server.scaffold.service-method: needs a server block",
		},
		{
			name:    "Template override of a scaffold block without the scaffold",
			cfg:     "server: {framework: chi}\ntemplates: {server.scaffold.service-method: x}\n",
			wantErr: config.ErrInvalid,
			wantMsg: "invalid config: templates.server.scaffold.service-method: needs server.scaffold.service",
		},
		{
			name:    "Template override file that is missing",
			cfg:     "server: {framework: chi}\ntemplates: {server.service-header: {file: ./header.tmpl}}\n",
			wantErr: ErrTemplateFile,
		},
		{
			name:    "Router override file that is missing",
			cfg:     "server: {framework: chi}\ntemplates: {server.router-extra: {file: ./extra.tmpl}}\n",
			wantErr: ErrTemplateFile,
		},
		{
			name: "Template override whose text is a path",
			cfg:  "server: {framework: chi}\n",
			edit: func(cfg *config.Config) {
				cfg.Templates = map[string]config.Template{"server.service-header": {Text: "./header.tmpl"}}
			},
			wantErr: config.ErrInvalid,
			wantMsg: `invalid config: templates.server.service-header: "./header.tmpl" is a path, want {file: ./header.tmpl}`,
		},
		{
			name:    "Template override that reads a key the user-context does not have",
			cfg:     "server: {framework: chi}\nuser-context: {owner: platform}\ntemplates: {server.service-header: \"// Owned by {{.User.team}}.\"}\n",
			wantErr: render.ErrExecute,
			wantMsg: `./gen.go: render: template: server.service-header:1:19: executing "server.service-header" at <.User.team>: map has no entry for key "team"`,
		},
		{
			name:    "Template override that writes a key the user-context gives no value",
			cfg:     "server: {framework: chi}\nuser-context: {owner: }\ntemplates: {server.service-header: \"// Owned by {{.User.owner}}.\"}\n",
			wantErr: render.ErrNoValue,
			wantMsg: "./gen.go: render: server.service-header: a value that is not set was written as <no value>",
		},
		{
			name:    "Template override that writes a missing key it asks for with index",
			cfg:     "server: {framework: chi}\ntemplates: {server.service-header: '// Owned by {{index .User \"owner\"}}.'}\n",
			wantErr: render.ErrNoValue,
			wantMsg: "./gen.go: render: server.service-header: a value that is not set was written as <no value>",
		},
		{
			name:    "Template override that calls import, which an extra file alone has",
			cfg:     "server: {framework: chi}\ntemplates: {server.service-header: '// {{import \"fmt\"}}'}\n",
			wantErr: config.ErrInvalid,
			wantMsg: `invalid config: templates.server.service-header: template: server.service-header:1: function "import" not defined`,
		},
		{
			name:    "Template override that calls expr, which an extra file alone has",
			cfg:     "server: {framework: chi}\ntemplates: {server.service-header: '// {{expr .Name}}'}\n",
			wantErr: config.ErrInvalid,
			wantMsg: `invalid config: templates.server.service-header: template: server.service-header:1: function "expr" not defined`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			if tc.setup != nil {
				tc.setup(t, dir)
			}
			cfg, err := config.Parse([]byte(tc.cfg), dir)
			require.NoError(t, err)
			if tc.edit != nil {
				tc.edit(cfg)
			}
			opts := tc.opts
			if tc.name != "No spec" {
				opts = append(opts, WithSpec([]byte(petSpec)))
			}

			res, err := Generate(context.Background(), cfg, opts...)

			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantMsg != "" {
				require.EqualError(t, err, tc.wantMsg)
			}
			assert.Nil(t, res)
		})
	}
}

// TestModelOfUnknownFramework names a framework the config takes but no router exists for, which
// validation rules out before Generate gets there.
func TestModelOfUnknownFramework(t *testing.T) {
	t.Parallel()

	cfg, err := config.Parse([]byte("server: {framework: chi}\n"), t.TempDir())
	require.NoError(t, err)
	cfg.Server.Framework = "express"
	g := &generation{cfg: cfg, opts: newOptions([]Option{WithSpec([]byte(petSpec))})}

	require.ErrorIs(t, g.model(context.Background()), ErrFramework)
}

// TestGenerateTemplateOverrides overrides one block from a file and two with text, the second of
// which ends like the name of a file. The first two read the user-context.
func TestGenerateTemplateOverrides(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "header.txt"), []byte("// Owned by {{.User.owner}}.\n"), 0o600))
	cfg, err := config.Parse([]byte(`server: {framework: chi}
client: {}
user-context: {owner: platform}
templates:
  server.service-header: {file: ./header.txt}
  server.request-options-extra: "Owner string // {{.User.owner}}"
  server.response-data-extra: // The owner is named in header.tmpl
  client.interface-header: "// {{.Name}} is owned by {{.User.owner}}."
`), dir)
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(storeSpec)))

	require.NoError(t, err)
	content := string(res.Files[0].Content)
	assert.Contains(t, content, "\n\n// Owned by platform.\n\n// ServiceInterface is what")
	assert.Contains(t, content, "\tOwner      string // platform\n\tRawRequest *http.Request\n")
	assert.Contains(t, content, "\tBody    any\n\t// The owner is named in header.tmpl\n\n\tcontentType string\n")
	assert.Contains(t, content, "\n\n// ClientInterface is owned by platform.\n\n// ClientInterface is what Client implements")
}

// TestGenerateImports lists packages in the config. A file imports one when its code names it,
// in the text of a block, of a replaced scaffold or of an x-go-type.
func TestGenerateImports(t *testing.T) {
	t.Parallel()

	const (
		base      = "package: api\noutput:\n  file: ./api/gen.go\n  files: {./models/models.go: [models]}\n"
		ofChi     = `chi "github.com/go-chi/chi/v5"`
		ofRuntime = `"github.com/mockzilla/mockzilla-codegen/pkg/runtime"`
		ofServer  = `"github.com/mockzilla/mockzilla-codegen/pkg/runtime/httpserver"`
		ofModels  = `"example.com/work/models"`
	)
	tests := []struct {
		name    string
		cfg     string
		spec    string
		want    map[string][]string
		has     string
		unused  []Diagnostic
		wantErr error
		wantMsg string
	}{
		{
			name: "Block names two of three listed packages",
			cfg: base + "server: {framework: chi}\n" +
				"imports: [{package: net/netip}, {package: example.com/shop/tenant, alias: tn}, {package: math/big}]\n" +
				"templates: {server.request-options-extra: \"Remote netip.Addr\\nTenant tn.ID\"}\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, `"net/netip"`, `tn "example.com/shop/tenant"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": nil,
			},
			unused: []Diagnostic{{
				Severity: SeverityWarning,
				Code:     "import-unused",
				Message:  "imports[2]: no generated file refers to big, so math/big is not imported",
			}},
		},
		{
			name: "Import under _ goes into every file, scaffolds too",
			cfg: base + "server: {framework: chi, scaffold: {service: ./api/service.go, main: ./cmd/main.go}}\n" +
				"imports: [{package: embed, alias: _}]\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `_ "embed"`, `"encoding/json"`, `"errors"`, `"net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"api/service.go":   {`"context"`, `_ "embed"`, `"errors"`},
				"cmd/main.go":      {`"context"`, `_ "embed"`, `"log/slog"`, `"net/http"`, `"os"`, `"os/signal"`, `"syscall"`, `"time"`, `"example.com/work/api"`},
				"models/models.go": {`_ "embed"`},
			},
		},
		{
			name: "Path listed under _ and under its name",
			cfg: base + "server: {framework: chi}\nimports: [{package: embed, alias: _}, {package: embed}]\n" +
				"templates: {server.request-options-extra: Files embed.FS}\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"embed"`, `"encoding/json"`, `"errors"`, `"net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": {`_ "embed"`},
			},
		},
		{
			name: "Path under _ and under a name no code names keeps its _ import",
			cfg:  base + "server: {framework: chi}\nimports: [{package: example.com/shop/models, alias: _}, {package: example.com/shop/models}]\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, `_ "example.com/shop/models"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": {`_ "example.com/shop/models"`},
			},
			unused: []Diagnostic{{
				Severity: SeverityWarning,
				Code:     "import-unused",
				Message:  "imports[1]: no generated file refers to models, so example.com/shop/models is not imported",
			}},
		},
		{
			name: "Listed package a block names keeps its name, the generator's of that name gets a number",
			cfg: base + "server: {framework: chi}\nimports: [{package: example.com/shop/models}]\n" +
				"templates: {server.request-options-extra: Owner models.Owner}\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, `"example.com/shop/models"`, `models2 "example.com/work/models"`, ofChi, ofRuntime, ofServer},
				"models/models.go": nil,
			},
		},
		{
			name: "Listed package no code names changes no name",
			cfg:  base + "server: {framework: chi}\nimports: [{package: example.com/shop/models}, {package: example.com/shop/context}]\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": nil,
			},
			unused: []Diagnostic{
				{Severity: SeverityWarning, Code: "import-unused", Message: "imports[0]: no generated file refers to models, so example.com/shop/models is not imported"},
				{Severity: SeverityWarning, Code: "import-unused", Message: "imports[1]: no generated file refers to context, so example.com/shop/context is not imported"},
			},
		},
		{
			name: "Listed alias of a package the generator imports is its name in the generated code too",
			cfg:  base + "server: {framework: chi}\nimports: [{package: net/http, alias: web}]\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `web "net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": nil,
			},
			has: "\tRawRequest *web.Request\n",
		},
		{
			name: "x-go-type names listed packages",
			cfg:  "package: api\noutput: {file: ./api/gen.go}\nimports: [{package: net/url}, {package: example.com/shop/tenant, alias: tn}]\n",
			spec: hostSpec,
			want: map[string][]string{"api/gen.go": {`"net/url"`, `tn "example.com/shop/tenant"`}},
		},
		{
			name: "Listed folder of the output is imported only by the file that names it",
			cfg: base + "server: {framework: chi}\nimports: [{package: example.com/work/api}, {package: example.com/work/models}]\n" +
				"templates: {server.request-options-extra: First models.Pet}\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"models/models.go": nil,
			},
			unused: []Diagnostic{{
				Severity: SeverityWarning,
				Code:     "import-unused",
				Message:  "imports[0]: no generated file refers to api, so example.com/work/api is not imported",
			}},
		},
		{
			name: "Scaffold block and extra file name a listed package",
			cfg: base + "server: {framework: chi, name: Pets, scaffold: {service: ./api/service.go}}\n" +
				"imports: [{package: example.com/shop/tenant, alias: tn}, {package: example.com/shop/errors}]\n" +
				"templates: {server.scaffold.service-fields: Tenant tn.ID}\n" +
				"extra-files: {./tenant/tenant.go: 'var Default tn.ID'}\n",
			want: map[string][]string{
				"api/gen.go":       {`"context"`, `"encoding/json"`, `"errors"`, `"net/http"`, ofModels, ofChi, ofRuntime, ofServer},
				"api/service.go":   {`"context"`, `"errors"`, `tn "example.com/shop/tenant"`},
				"models/models.go": nil,
				"tenant/tenant.go": {`tn "example.com/shop/tenant"`},
			},
			unused: []Diagnostic{{
				Severity: SeverityWarning,
				Code:     "import-unused",
				Message:  "imports[1]: no generated file refers to errors, so example.com/shop/errors is not imported",
			}},
		},
		{
			name: "Block names the listed folder it is written in",
			cfg: base + "server: {framework: chi}\nimports: [{package: example.com/work/api}]\n" +
				"templates: {server.request-options-extra: Self api.Pet}\n",
			wantErr: layout.ErrImportCycle,
			wantMsg: "import cycle: api -> api (server.service uses example.com/work/api)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Parse([]byte(tc.cfg), workDir(t))
			require.NoError(t, err)

			res, err := Generate(context.Background(), cfg, WithSpec([]byte(cmp.Or(tc.spec, storeSpec))))

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.EqualError(t, err, tc.wantMsg)
				return
			}
			require.NoError(t, err)
			var unused []Diagnostic
			for _, d := range res.Diagnostics {
				if d.Code == "import-unused" {
					unused = append(unused, d)
				}
			}
			assert.Equal(t, tc.want, importLines(t, res))
			assert.Equal(t, tc.unused, unused)
			assert.Contains(t, string(res.Files[0].Content), tc.has)
		})
	}
}

func TestGenerationRenderErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		tmpl    string
		wantErr error
	}{
		{name: "Part template that fails", tmpl: "{{.Missing}}", wantErr: render.ErrExecute},
		{name: "Part that is no Go", tmpl: "type {", wantErr: gocode.ErrFormat},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg, err := config.Parse(nil, "/work")
			require.NoError(t, err)
			gen := models.New(&gomodel.Model{})
			lay, err := layout.Plan(cfg, gen.Parts(), layout.Module{})
			require.NoError(t, err)
			set := models.Templates()
			set.FS = fstest.MapFS{"templates/part.tmpl": {Data: []byte(tc.tmpl)}}
			engine, err := render.New([]render.Set{set}, render.Options{Format: true})
			require.NoError(t, err)
			g := &generation{cfg: cfg, gen: gen, lay: lay, engine: engine}

			err = g.render()

			require.ErrorIs(t, err, tc.wantErr)
			assert.ErrorContains(t, err, "./gen.go: ")
		})
	}
}

func TestGenerateServiceAndClientOfOneNameInTwoPackages(t *testing.T) {
	t.Parallel()

	cfg, err := config.Parse([]byte("server: {framework: chi, name: Pets}\nclient: {name: Pets}\noutput: {module: example.com/pets, files: {./client/client.go: [client]}}\n"), t.TempDir())
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(petSpec)))

	require.NoError(t, err)
	assert.Len(t, res.Files, 2)
}

func TestGenerateReportsTheClientDiagnostics(t *testing.T) {
	t.Parallel()

	const streamSpec = `openapi: 3.1.0
info: {title: events, version: "1"}
paths:
  /events:
    get:
      operationId: getEvents
      responses:
        "200":
          description: events
          content:
            text/event-stream: {schema: {type: object, properties: {seq: {type: integer}}}}
`
	dir := t.TempDir()
	cfg, err := config.Parse([]byte("package: events\nclient: {}\noutput: {file: ./api/gen.go}\n"), dir)
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(streamSpec)))

	require.NoError(t, err)
	assert.Contains(t, res.Diagnostics, Diagnostic{
		Severity: SeverityWarning,
		Code:     "stream-only",
		Pointer:  "/paths/~1events/get",
		Line:     5,
		Col:      5,
		Message:  "GetEvents answers only as text/event-stream, which GetEvents reads whole; set client.streaming to read it as it arrives",
	})
}

func TestGenerateReportsTheMCPDiagnostics(t *testing.T) {
	t.Parallel()

	const toolSpec = `openapi: 3.1.0
info: {title: tools, version: "1"}
paths:
  /ping:
    get:
      operationId: ping
      x-mcp: {name: "ping me"}
      responses:
        "204": {description: pong}
`
	dir := t.TempDir()
	cfg, err := config.Parse([]byte("package: tools\nclient: {}\nmcp: {}\noutput: {file: ./api/gen.go}\n"), dir)
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(toolSpec)))

	require.NoError(t, err)
	assert.Contains(t, res.Diagnostics, Diagnostic{
		Severity: SeverityWarning,
		Code:     "mcp-tool-name",
		Pointer:  "/paths/~1ping/get/x-mcp/name",
		Line:     5,
		Col:      5,
		Message:  `x-mcp.name "ping me" is no tool name, which has letters, digits, _ - and . up to 128 characters; the tool is named "ping"`,
	})
	assert.Equal(t, []string{
		"models.types", "models.enums", "models.unions", "models.params", "models.bodies", "models.responses",
		"client.options", "client.core", "client.operations", "mcp.inputs", "mcp.tools",
	}, res.Files[0].Parts)
}

// An empty key names no status, so its response is left out.
func TestGenerateWithAnEmptyResponseKey(t *testing.T) {
	t.Parallel()

	const emptyKeySpec = `openapi: 3.1.0
info: {title: pets, version: "1"}
paths:
  /pets:
    get:
      operationId: listPets
      responses:
        "200": {description: pets}
        "": {description: no status}
`
	dir := t.TempDir()
	cfg, err := config.Parse([]byte("package: pets\nserver: {framework: chi}\nclient: {}\noutput: {file: ./api/gen.go}\n"), dir)
	require.NoError(t, err)

	res, err := Generate(context.Background(), cfg, WithSpec([]byte(emptyKeySpec)))

	require.NoError(t, err)
	assert.Contains(t, res.Diagnostics, Diagnostic{
		Severity: SeverityWarning,
		Code:     "invalid-status",
		Pointer:  "/paths/~1pets/get/responses/",
		Line:     9,
		Col:      9,
		Message:  `response key "" is not a status code, a range or default; the response is left out`,
	})
	require.Len(t, res.Files, 1)
	assert.Contains(t, string(res.Files[0].Content), "func NewListPetsResponseData() *ListPetsResponseData {\n")
}

// declarations generates data with text in place of TEXT and lists what each file declares.
func declarations(t *testing.T, data, text string) map[string][]string {
	t.Helper()

	quoted, err := json.Marshal(text)
	require.NoError(t, err)
	cfg, err := config.Parse([]byte(specTextConfig), t.TempDir())
	require.NoError(t, err)
	res, err := Generate(context.Background(), cfg, WithSpec([]byte(strings.ReplaceAll(data, "TEXT", string(quoted[1:len(quoted)-1])))))
	require.NoError(t, err)

	out := make(map[string][]string, len(res.Files))
	for _, f := range res.Files {
		for line := range strings.Lines(string(f.Content)) {
			assert.False(t, strings.HasPrefix(line, "//go:"), "%s: %s", f.Path, line)
		}
		parsed, parseErr := parser.ParseFile(token.NewFileSet(), "", f.Content, parser.SkipObjectResolution)
		require.NoError(t, parseErr, f.Path)
		ast.Inspect(parsed, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				assert.NotEqual(t, "planted", id.Name, f.Path)
			}
			return true
		})

		var decls []string
		for _, d := range parsed.Decls {
			kind := "func"
			if g, ok := d.(*ast.GenDecl); ok {
				kind = g.Tok.String() + " " + strconv.Itoa(len(g.Specs))
			}
			decls = append(decls, kind)
		}
		out[filepath.Base(f.Path)] = decls
	}
	return out
}
