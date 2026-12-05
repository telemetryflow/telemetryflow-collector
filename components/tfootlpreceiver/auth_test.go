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
package tfootlpreceiver

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
)

// fakeVerifier is a test double for an authenticator extension.
type fakeVerifier struct {
	wantKeyID     string
	wantKeySecret string
}

func (f fakeVerifier) VerifyInbound(keyID, keySecret string) bool {
	return keyID == f.wantKeyID && keySecret == f.wantKeySecret
}

func v2LogsRequest(t *testing.T, keyID, keySecret string) *http.Request {
	t.Helper()
	ld := plog.NewLogs()
	ld.ResourceLogs().AppendEmpty().ScopeLogs().AppendEmpty().LogRecords().AppendEmpty().Body().SetStr("v2-secret")
	protoData, err := plogotlp.NewExportRequestFromLogs(ld).MarshalProto()
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/v2/logs", bytes.NewReader(protoData))
	req.Header.Set("Content-Type", "application/x-protobuf")
	if keyID != "" {
		req.Header.Set("X-TelemetryFlow-Key-ID", keyID)
	}
	if keySecret != "" {
		req.Header.Set("X-TelemetryFlow-Key-Secret", keySecret)
	}
	return req
}

// TestValidateSecret_RejectsWrongSecret verifies that when validate_secret is on
// and an authenticator is wired, a well-formed but incorrect secret is rejected
// (real verification, not just a tfs_ prefix check).
func TestValidateSecret_RejectsWrongSecret(t *testing.T) {
	r := newTestReceiver(t)
	r.cfg.V2Auth.Required = true
	r.cfg.V2Auth.ValidateSecret = true
	r.verifier = fakeVerifier{wantKeyID: "tfk_abc", wantKeySecret: "tfs_correct"}

	sink := new(consumertest.LogsSink)
	r.registerLogsConsumer(sink)

	rr := httptest.NewRecorder()
	r.handleLogs(rr, v2LogsRequest(t, "tfk_abc", "tfs_wrong"))

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Equal(t, 0, sink.LogRecordCount())
}

// TestValidateSecret_AcceptsCorrectSecret verifies the happy path through real
// secret verification.
func TestValidateSecret_AcceptsCorrectSecret(t *testing.T) {
	r := newTestReceiver(t)
	r.cfg.V2Auth.Required = true
	r.cfg.V2Auth.ValidateSecret = true
	r.verifier = fakeVerifier{wantKeyID: "tfk_abc", wantKeySecret: "tfs_correct"}

	sink := new(consumertest.LogsSink)
	r.registerLogsConsumer(sink)

	rr := httptest.NewRecorder()
	r.handleLogs(rr, v2LogsRequest(t, "tfk_abc", "tfs_correct"))

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, 1, sink.LogRecordCount())
}

// TestValidateSecret_MissingSecretRejected verifies that validate_secret rejects
// a request that omits the secret entirely, even without a verifier wired.
func TestValidateSecret_MissingSecretRejected(t *testing.T) {
	r := newTestReceiver(t)
	r.cfg.V2Auth.Required = true
	r.cfg.V2Auth.ValidateSecret = true

	sink := new(consumertest.LogsSink)
	r.registerLogsConsumer(sink)

	rr := httptest.NewRecorder()
	r.handleLogs(rr, v2LogsRequest(t, "tfk_abc", ""))

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Equal(t, 0, sink.LogRecordCount())
}

// TestValidateSecret_BadSecretFormatRejected verifies the format floor still
// applies (secret must look like tfs_xxx).
func TestValidateSecret_BadSecretFormatRejected(t *testing.T) {
	r := newTestReceiver(t)
	r.cfg.V2Auth.Required = true
	r.cfg.V2Auth.ValidateSecret = true
	r.verifier = fakeVerifier{wantKeyID: "tfk_abc", wantKeySecret: "tfs_correct"}

	sink := new(consumertest.LogsSink)
	r.registerLogsConsumer(sink)

	rr := httptest.NewRecorder()
	r.handleLogs(rr, v2LogsRequest(t, "tfk_abc", "not_a_secret"))

	assert.Equal(t, http.StatusUnauthorized, rr.Code)
	assert.Equal(t, 0, sink.LogRecordCount())
}
