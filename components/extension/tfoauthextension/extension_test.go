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
	"testing"

	"go.opentelemetry.io/collector/config/configopaque"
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
