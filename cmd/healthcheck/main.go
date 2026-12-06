// TelemetryFlow Collector - AI-Powered Observability & Incident Response Management (IRM) Platform
// Copyright (c) 2024-2026 Telemetri Data Indonesia. All rights reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// healthcheck is a tiny, statically linked (CGO_ENABLED=0) probe used by the
// container HEALTHCHECK. The distroless/static runtime image ships no shell and
// no curl, so this binary replaces the previous `curl -f http://localhost:13133/`
// healthcheck. It performs a single GET against the collector's health_check
// extension and exits 0 when healthy, 1 otherwise.
//
// The target endpoint can be overridden with TFO_HEALTHCHECK_URL (defaults to
// http://localhost:13133/).

package main

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"
)

const (
	defaultURL     = "http://localhost:13133/"
	requestTimeout = 5 * time.Second
)

// resolveURL normalizes and validates the healthcheck target. The value comes
// from TFO_HEALTHCHECK_URL, which is operator-controlled deployment
// configuration rather than external user input. Restricting the scheme to
// http/https rejects non-HTTP SSRF vectors (file://, gopher://, unix://, ...)
// as defense in depth before the URL ever reaches an HTTP client.
func resolveURL(raw string) (string, error) {
	if raw == "" {
		raw = defaultURL
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid healthcheck URL %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported healthcheck URL scheme %q (want http or https)", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("healthcheck URL %q is missing a host", raw)
	}
	return u.String(), nil
}

// probe performs a single GET against the collector health_check extension and
// returns nil when the endpoint reports healthy (any 2xx/3xx status).
func probe(target string) error {
	client := &http.Client{Timeout: requestTimeout}

	// #nosec G704 -- target is operator-controlled deployment configuration
	// (TFO_HEALTHCHECK_URL), not external user input, and resolveURL has already
	// constrained it to a well-formed http/https URL.
	resp, err := client.Get(target)
	if err != nil {
		return fmt.Errorf("healthcheck request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// The health_check extension returns 200 when serving and 503 when the
	// pipeline is not ready.
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("unhealthy status %d", resp.StatusCode)
	}
	return nil
}

func main() {
	target, err := resolveURL(os.Getenv("TFO_HEALTHCHECK_URL"))
	if err != nil {
		os.Exit(1)
	}

	if err := probe(target); err != nil {
		os.Exit(1)
	}

	os.Exit(0)
}
