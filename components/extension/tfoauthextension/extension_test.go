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
package tfoauthextension

import (
	"context"
	"testing"

	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/config/configopaque"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func newTestExt(id, secret string) *tfoAuthExtension {
	return &tfoAuthExtension{
		cfg: &Config{
			APIKeyID:     configopaque.String(id),
			APIKeySecret: configopaque.String(secret),
		},
	}
}

func TestVerifyInbound(t *testing.T) {
	cases := []struct {
		name      string
		cfgID     string
		cfgSecret string
		gotID     string
		gotSecret string
		want      bool
	}{
		{"valid", "tfk_abc", "tfs_secret", "tfk_abc", "tfs_secret", true},
		{"wrong_secret", "tfk_abc", "tfs_secret", "tfk_abc", "tfs_nope", false},
		{"wrong_id", "tfk_abc", "tfs_secret", "tfk_zzz", "tfs_secret", false},
		{"empty_input", "tfk_abc", "tfs_secret", "", "", false},
		{"passthrough_failclosed", "", "", "tfk_abc", "tfs_secret", false},
		{"passthrough_both_empty", "", "", "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestExt(tc.cfgID, tc.cfgSecret)
			if got := e.VerifyInbound(tc.gotID, tc.gotSecret); got != tc.want {
				t.Fatalf("VerifyInbound(%q,%q) = %v, want %v", tc.gotID, tc.gotSecret, got, tc.want)
			}
		})
	}
}

// TestAuthenticate_GRPCServerAuthenticator exercises the extensionauth.Server
// path used by the OTLP gRPC receiver. Every failure must map to
// gRPC UNAUTHENTICATED(16); a valid pair must authenticate and attach the key id.
func TestAuthenticate_GRPCServerAuthenticator(t *testing.T) {
	// Active configured credential the authenticator verifies against.
	const (
		cfgID     = "tfk_active"
		cfgSecret = "tfs_active_secret"
	)

	md := func(id, secret string) map[string][]string {
		m := map[string][]string{}
		if id != "" {
			m["x-telemetryflow-key-id"] = []string{id}
		}
		if secret != "" {
			m["x-telemetryflow-key-secret"] = []string{secret}
		}
		return m
	}

	cases := []struct {
		name     string
		sources  map[string][]string
		cfgID    string
		cfgSec   string
		wantErr  bool
		wantCode codes.Code
	}{
		{"valid_key", md(cfgID, cfgSecret), cfgID, cfgSecret, false, codes.OK},
		{"wrong_secret", md(cfgID, "tfs_wrong"), cfgID, cfgSecret, true, codes.Unauthenticated},
		{"unknown_key_id", md("tfk_other", cfgSecret), cfgID, cfgSecret, true, codes.Unauthenticated},
		{"missing_metadata", md("", ""), cfgID, cfgSecret, true, codes.Unauthenticated},
		{"missing_secret_only", md(cfgID, ""), cfgID, cfgSecret, true, codes.Unauthenticated},
		{"bad_id_format", md("bad_id", cfgSecret), cfgID, cfgSecret, true, codes.Unauthenticated},
		{"bad_secret_format", md(cfgID, "bad_secret"), cfgID, cfgSecret, true, codes.Unauthenticated},
		// Disabled/expired key modeled locally as no active credential to verify
		// against (fail-closed passthrough). Authoritative state lives in the platform.
		{"disabled_or_expired_key", md(cfgID, cfgSecret), "", "", true, codes.Unauthenticated},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newTestExt(tc.cfgID, tc.cfgSec)
			ctx, err := e.Authenticate(context.Background(), tc.sources)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if got := status.Code(err); got != tc.wantCode {
					t.Fatalf("gRPC code = %v, want %v (err=%v)", got, tc.wantCode, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			// On success the authenticated key id is attached as client auth data.
			auth := client.FromContext(ctx).Auth
			if auth == nil {
				t.Fatalf("expected client auth data on context, got nil")
			}
			if got := auth.GetAttribute("api_key_id"); got != cfgID {
				t.Fatalf("auth api_key_id = %v, want %q", got, cfgID)
			}
		})
	}
}

// TestAuthenticate_CaseInsensitiveHeaders verifies HTTP-canonical header casing
// (as confighttp would pass it) resolves the same as lower-case gRPC metadata.
func TestAuthenticate_CaseInsensitiveHeaders(t *testing.T) {
	e := newTestExt("tfk_active", "tfs_active_secret")
	sources := map[string][]string{
		"X-TelemetryFlow-Key-ID":     {"tfk_active"},
		"X-TelemetryFlow-Key-Secret": {"tfs_active_secret"},
	}
	if _, err := e.Authenticate(context.Background(), sources); err != nil {
		t.Fatalf("case-insensitive header lookup failed: %v", err)
	}
}
