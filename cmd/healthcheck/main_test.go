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

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestResolveURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr bool
	}{
		{name: "empty defaults to localhost", raw: "", want: defaultURL},
		{name: "valid http", raw: "http://collector:13133/", want: "http://collector:13133/"},
		{name: "valid https with path", raw: "https://collector:13133/healthz", want: "https://collector:13133/healthz"},
		{name: "file scheme rejected", raw: "file:///etc/passwd", wantErr: true},
		{name: "gopher scheme rejected", raw: "gopher://attacker:70/", wantErr: true},
		{name: "unix scheme rejected", raw: "unix:///var/run/docker.sock", wantErr: true},
		{name: "missing host rejected", raw: "http://", wantErr: true},
		{name: "unparseable rejected", raw: "http://[::1", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := resolveURL(tt.raw)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveURL(%q) = %q, want error", tt.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveURL(%q) unexpected error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Errorf("resolveURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  int
		wantErr bool
	}{
		{name: "200 OK is healthy", status: http.StatusOK, wantErr: false},
		{name: "204 No Content is healthy", status: http.StatusNoContent, wantErr: false},
		{name: "301 is healthy", status: http.StatusMovedPermanently, wantErr: false},
		{name: "503 Service Unavailable is unhealthy", status: http.StatusServiceUnavailable, wantErr: true},
		{name: "500 Internal Server Error is unhealthy", status: http.StatusInternalServerError, wantErr: true},
		{name: "404 Not Found is unhealthy", status: http.StatusNotFound, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()

			err := probe(srv.URL)
			if (err != nil) != tt.wantErr {
				t.Fatalf("probe(status=%d) error = %v, wantErr = %v", tt.status, err, tt.wantErr)
			}
		})
	}
}

func TestProbeConnectionError(t *testing.T) {
	t.Parallel()

	// Start then immediately close a server so nothing is listening on the URL.
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	target := srv.URL
	srv.Close()

	if err := probe(target); err == nil {
		t.Fatal("probe to closed server: want error, got nil")
	}
}
