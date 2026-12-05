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
	"crypto/subtle"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go.opentelemetry.io/collector/client"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/extension"
	"go.opentelemetry.io/collector/extension/extensionauth"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// gRPC/HTTP metadata header names carrying the TFO API key credentials.
// gRPC metadata keys are always lower-case; HTTP headers are canonicalized.
// Lookups are case-insensitive so the same authenticator serves both.
const (
	metaKeyID     = "x-telemetryflow-key-id"
	metaKeySecret = "x-telemetryflow-key-secret"
)

// Ensure the extension satisfies the collector's server-authenticator contract
// so it can be referenced from a receiver's `auth:` configuration (configauth).
var _ extensionauth.Server = (*tfoAuthExtension)(nil)

// tfoAuthExtension provides TFO API key authentication.
type tfoAuthExtension struct {
	cfg      *Config
	settings *extension.Settings
	logger   *zap.Logger
	client   *http.Client
}

// newTFOAuthExtension creates a new TFO auth extension.
func newTFOAuthExtension(cfg *Config, set *extension.Settings) (*tfoAuthExtension, error) {
	return &tfoAuthExtension{
		cfg:      cfg,
		settings: set,
		logger:   set.Logger,
		client: &http.Client{
			Timeout: 30 * time.Second,
		},
	}, nil
}

// Start implements component.Component.
func (e *tfoAuthExtension) Start(ctx context.Context, host component.Host) error {
	e.logger.Info("TFO auth extension started",
		zap.String("api_key_id", maskAPIKey(string(e.cfg.APIKeyID))),
		zap.Bool("validate_on_start", e.cfg.ValidateOnStart),
	)

	if e.cfg.ValidateOnStart && e.cfg.ValidationEndpoint != "" {
		if err := e.validateCredentials(ctx); err != nil {
			return fmt.Errorf("API key validation failed: %w", err)
		}
		e.logger.Info("API key validated successfully")
	}

	return nil
}

// Shutdown implements component.Component.
func (e *tfoAuthExtension) Shutdown(ctx context.Context) error {
	e.logger.Info("TFO auth extension stopped")
	return nil
}

// GetAPIKeyID returns the API Key ID.
// Implements the AuthProvider interface for tfoexporter.
func (e *tfoAuthExtension) GetAPIKeyID() string {
	return string(e.cfg.APIKeyID)
}

// GetAPIKeySecret returns the API Key Secret.
// Implements the AuthProvider interface for tfoexporter.
func (e *tfoAuthExtension) GetAPIKeySecret() string {
	return string(e.cfg.APIKeySecret)
}

// VerifyInbound cryptographically verifies an inbound API Key ID + Secret pair
// presented by a client to the TFO OTLP receiver's authenticated (v2) endpoints.
//
// Verification uses crypto/subtle.ConstantTimeCompare for both the key ID and
// the secret so that comparison time does not leak how much of a credential
// matched. The configured credential pair (api_key_id / api_key_secret) is the
// source of truth; the receiver never stores secret material itself.
//
// It returns false (fail-closed) when the extension is in passthrough mode
// (no credentials configured) — a receiver that requires secret validation
// must be wired to an extension that actually holds credentials.
func (e *tfoAuthExtension) VerifyInbound(keyID, keySecret string) bool {
	wantID := string(e.cfg.APIKeyID)
	wantSecret := string(e.cfg.APIKeySecret)

	// Fail-closed: cannot verify a secret we do not hold.
	if wantID == "" || wantSecret == "" {
		return false
	}

	idMatch := subtle.ConstantTimeCompare([]byte(keyID), []byte(wantID)) == 1
	secretMatch := subtle.ConstantTimeCompare([]byte(keySecret), []byte(wantSecret)) == 1

	// Evaluate both before returning so the branch does not short-circuit and
	// leak which field failed via timing.
	return idMatch && secretMatch
}

// validateCredentials validates the API key against the validation endpoint.
func (e *tfoAuthExtension) validateCredentials(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, e.cfg.ValidationEndpoint, nil)
	if err != nil {
		return fmt.Errorf("failed to create validation request: %w", err)
	}

	req.Header.Set("X-TelemetryFlow-Key-ID", string(e.cfg.APIKeyID))
	req.Header.Set("X-TelemetryFlow-Key-Secret", string(e.cfg.APIKeySecret))

	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("validation request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Read and discard body
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("invalid API credentials")
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected validation response: %d", resp.StatusCode)
	}

	return nil
}

// Authenticate implements extensionauth.Server so the TFO auth extension can be
// wired as the OTLP gRPC receiver's server-side authenticator (configauth).
//
// It reads the TFO API key id + secret from request metadata (gRPC metadata or
// HTTP headers, looked up case-insensitively), enforces the tfk_/tfs_ format
// floor used by the HTTP v2 path, then verifies the pair with the same
// constant-time keyed comparison (VerifyInbound). On success the authenticated
// key id is attached to the context as client auth data so downstream
// components derive tenancy from the key — never from the payload.
//
// Fail-closed: any missing, malformed, or non-matching credential is rejected
// with gRPC UNAUTHENTICATED(16). Disabled/expired key-state and rate limiting
// are enforced authoritatively by the TFO Platform backend the collector
// forwards to; locally the extension verifies the configured active credential.
func (e *tfoAuthExtension) Authenticate(ctx context.Context, sources map[string][]string) (context.Context, error) {
	keyID := firstHeaderValue(sources, metaKeyID)
	keySecret := firstHeaderValue(sources, metaKeySecret)

	if keyID == "" || keySecret == "" {
		return ctx, status.Error(codes.Unauthenticated,
			"missing TelemetryFlow API key metadata (x-telemetryflow-key-id / x-telemetryflow-key-secret)")
	}
	if !strings.HasPrefix(keyID, "tfk_") {
		return ctx, status.Error(codes.Unauthenticated,
			"invalid TelemetryFlow API Key ID format (expected tfk_xxx)")
	}
	if !strings.HasPrefix(keySecret, "tfs_") {
		return ctx, status.Error(codes.Unauthenticated,
			"invalid TelemetryFlow API Key Secret format (expected tfs_xxx)")
	}
	if !e.VerifyInbound(keyID, keySecret) {
		// Covers a wrong secret, an unknown/rotated key id, and the fail-closed
		// passthrough case (no active credential configured to verify against).
		return ctx, status.Error(codes.Unauthenticated, "invalid TelemetryFlow API credentials")
	}

	// Attach the authenticated key id to the context (org-from-key, not payload).
	info := client.FromContext(ctx)
	info.Auth = &tfoAuthData{keyID: keyID}
	return client.NewContext(ctx, info), nil
}

// firstHeaderValue returns the first value for the given header, matching the
// key case-insensitively. gRPC metadata uses lower-case keys while HTTP headers
// are canonicalized, so a case-insensitive scan handles both transports.
func firstHeaderValue(sources map[string][]string, key string) string {
	if v, ok := sources[key]; ok && len(v) > 0 {
		return v[0]
	}
	for k, v := range sources {
		if strings.EqualFold(k, key) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

// tfoAuthData carries the authenticated principal downstream. It implements
// client.AuthData so pipeline components can read the verified API key id
// (tenancy is derived from this, never from telemetry payload attributes).
type tfoAuthData struct {
	keyID string
}

func (d *tfoAuthData) GetAttribute(name string) any {
	switch name {
	case "api_key_id":
		return d.keyID
	default:
		return nil
	}
}

func (d *tfoAuthData) GetAttributeNames() []string {
	return []string{"api_key_id"}
}

// maskAPIKey masks an API key for logging (shows first 8 chars only).
func maskAPIKey(key string) string {
	if len(key) <= 8 {
		return "****"
	}
	return key[:8] + "****"
}
