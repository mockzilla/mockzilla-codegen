// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

package prepare

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/mockzilla/mockzilla-codegen/internal/bundle"
)

const fetchTimeout = 30 * time.Second

// read reads a file, or fetches a URL with a GET that gives up after fetchTimeout. allows is asked
// about the URL and about each one a redirect leads to.
func read(ctx context.Context, loc string, allows func(*url.URL) bool) ([]byte, error) {
	if !bundle.IsURL(loc) {
		data, err := os.ReadFile(loc)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrRead, err)
		}
		return data, nil
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRead, err)
	}

	client := *http.DefaultClient
	client.Transport = &hostTransport{allows: allows, from: req.URL.Redacted(), next: cmp.Or(client.Transport, http.DefaultTransport)}
	resp, err := client.Do(req)
	switch {
	case errors.Is(err, ErrRemoteRef):
		return nil, errors.Unwrap(err)
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrRead, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s: %s", ErrRead, loc, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrRead, loc, err)
	}
	return data, nil
}
