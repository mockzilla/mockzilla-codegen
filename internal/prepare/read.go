// Copyright (c) 2026 Mockzilla
// SPDX-License-Identifier: MIT
// Licensed under the MIT License, see LICENSE in the repository root. This copyright notice and
// permission notice shall be included in all copies or substantial portions of the Software.

package prepare

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/mockzilla/mockzilla-codegen/internal/bundle"
)

const fetchTimeout = 30 * time.Second

// read reads a file, or fetches a URL with a GET that gives up after fetchTimeout. It also returns
// where the data came from: loc, or the URL a redirect led to.
func read(ctx context.Context, client *http.Client, loc string) (data []byte, from string, err error) {
	if !bundle.IsURL(loc) {
		if data, err = os.ReadFile(loc); err != nil {
			return nil, "", fmt.Errorf("%w: %w", ErrRead, err)
		}
		return data, loc, nil
	}

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrRead, err)
	}
	resp, err := client.Do(req)
	switch {
	case errors.Is(err, ErrRemoteRef):
		return nil, "", errors.Unwrap(err)
	case err != nil:
		return nil, "", fmt.Errorf("%w: %w", ErrRead, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("%w: %s: %s", ErrRead, loc, resp.Status)
	}
	if data, err = io.ReadAll(resp.Body); err != nil {
		return nil, "", fmt.Errorf("%w: %s: %w", ErrRead, loc, err)
	}
	return data, resp.Request.URL.String(), nil
}
