// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

package codegen

import (
	"github.com/mockzilla/mockzilla-codegen/internal/provider"
	"github.com/mockzilla/mockzilla-codegen/internal/provider/libopenapi"
)

type Option func(*options)

type options struct {
	spec      []byte
	redirects []string
	provider  provider.Provider
}

// WithSpec passes the spec in memory instead of reading spec.path. When spec.path is set it still
// names the spec, so refs to other files resolve next to it, on its host when it is a URL;
// otherwise they resolve against the config's folder.
func WithSpec(data []byte) Option {
	return func(o *options) {
		o.spec = data
	}
}

// WithRedirects names the URLs the spec in memory was redirected to when you fetched it from
// spec.path. Its refs may lead to their hosts too.
func WithRedirects(urls ...string) Option {
	return func(o *options) {
		o.redirects = urls
	}
}

// withProvider replaces the spec reader; tests use it to reach failures a real spec cannot cause.
func withProvider(p provider.Provider) Option {
	return func(o *options) {
		o.provider = p
	}
}

func newOptions(opts []Option) options {
	o := options{provider: libopenapi.New()}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}
