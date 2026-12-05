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
package components_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/config/configauth"
	"go.opentelemetry.io/collector/config/confignet"
	"go.opentelemetry.io/collector/config/configopaque"
	"go.opentelemetry.io/collector/config/configoptional"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/extension/extensiontest"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/telemetryflow/telemetryflow-collector/components/extension/tfoauthextension"
	"github.com/telemetryflow/telemetryflow-collector/components/tfootlpreceiver"
)

// hostWithExtensions exposes a fixed extension set so the receiver can resolve
// its configured gRPC authenticator (via configgrpc ServerConfig.Auth).
type hostWithExtensions struct {
	component.Host
	exts map[component.ID]component.Component
}

func (h hostWithExtensions) GetExtensions() map[component.ID]component.Component { return h.exts }

func oneSpanRequest() ptraceotlp.ExportRequest {
	td := ptrace.NewTraces()
	td.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty().SetName("grpc-auth-span")
	return ptraceotlp.NewExportRequestFromTraces(td)
}

// freeLoopbackAddr reserves and releases an ephemeral loopback port.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := lis.Addr().String()
	require.NoError(t, lis.Close())
	return addr
}

// waitListening blocks until the gRPC server goroutine is accepting connections.
func waitListening(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("gRPC server did not start listening on %s", addr)
}

// TestGRPCServerAuthenticator_EnforcesAPIKey proves the OTLP gRPC receiver
// enforces per-request API-key auth via the tfoauth server-authenticator
// (extensionauth.Server) wired through configgrpc ServerConfig.Auth.
//
// The receiver starting at all with auth configured proves tfoauth satisfies
// extensionauth.Server (otherwise configgrpc.ToServer returns errNotServer).
func TestGRPCServerAuthenticator_EnforcesAPIKey(t *testing.T) {
	ctx := context.Background()

	const (
		keyID     = "tfk_grpc_test"
		keySecret = "tfs_grpc_secret"
	)

	// tfoauth extension holding the one active credential.
	authFactory := tfoauthextension.NewFactory()
	authCfg := authFactory.CreateDefaultConfig().(*tfoauthextension.Config)
	authCfg.APIKeyID = configopaque.String(keyID)
	authCfg.APIKeySecret = configopaque.String(keySecret)
	authID := component.MustNewID("tfoauth")
	authExt, err := authFactory.Create(ctx, extensiontest.NewNopSettings(component.MustNewType("tfoauth")), authCfg)
	require.NoError(t, err)

	addr := freeLoopbackAddr(t)

	// Receiver: gRPC only, auth wired to the tfoauth extension, no TLS (isolate auth).
	recvFactory := tfootlpreceiver.NewFactory()
	rc := recvFactory.CreateDefaultConfig().(*tfootlpreceiver.Config)
	rc.Protocols.HTTP = nil
	rc.Protocols.GRPC.NetAddr.Endpoint = addr
	rc.Protocols.GRPC.NetAddr.Transport = confignet.TransportTypeTCP
	rc.Protocols.GRPC.ServerConfig.Auth = configoptional.Some(configauth.Config{AuthenticatorID: authID})

	sink := new(consumertest.TracesSink)
	recv, err := recvFactory.CreateTraces(ctx, receivertest.NewNopSettings(component.MustNewType("tfootlp")), rc, sink)
	require.NoError(t, err)

	host := hostWithExtensions{
		Host: componenttest.NewNopHost(),
		exts: map[component.ID]component.Component{authID: authExt},
	}

	require.NoError(t, authExt.Start(ctx, host))
	defer func() { _ = authExt.Shutdown(ctx) }()
	require.NoError(t, recv.Start(ctx, host)) // wiring proof: resolves tfoauth as extensionauth.Server
	defer func() { _ = recv.Shutdown(ctx) }()

	waitListening(t, addr)

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	grpcClient := ptraceotlp.NewGRPCClient(conn)

	t.Run("no_metadata_rejected", func(t *testing.T) {
		_, err := grpcClient.Export(ctx, oneSpanRequest())
		require.Error(t, err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("wrong_secret_rejected", func(t *testing.T) {
		md := metadata.New(map[string]string{
			"x-telemetryflow-key-id":     keyID,
			"x-telemetryflow-key-secret": "tfs_wrong",
		})
		_, err := grpcClient.Export(metadata.NewOutgoingContext(ctx, md), oneSpanRequest())
		require.Error(t, err)
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("valid_key_accepted", func(t *testing.T) {
		md := metadata.New(map[string]string{
			"x-telemetryflow-key-id":     keyID,
			"x-telemetryflow-key-secret": keySecret,
		})
		_, err := grpcClient.Export(metadata.NewOutgoingContext(ctx, md), oneSpanRequest())
		require.NoError(t, err)
		require.Equal(t, 1, sink.SpanCount())
	})
}
