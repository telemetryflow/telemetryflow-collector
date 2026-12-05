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
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/pdata/plog/plogotlp"
	"go.opentelemetry.io/collector/pdata/pmetric/pmetricotlp"
	"go.opentelemetry.io/collector/pdata/ptrace/ptraceotlp"
	"go.opentelemetry.io/collector/receiver"
	"go.uber.org/zap"
	"google.golang.org/grpc"
)

// inboundVerifier is implemented by auth extensions (e.g. tfoauth) that can
// cryptographically verify an inbound API Key ID + Secret. It is resolved from
// the collector host's extensions when v2_auth.authenticator is configured and
// is used to verify the secret (not just its format) on v2 endpoints.
type inboundVerifier interface {
	VerifyInbound(keyID, keySecret string) bool
}

// tfoOTLPReceiver is the TFO-enhanced OTLP receiver with v1/v2 endpoint support.
type tfoOTLPReceiver struct {
	cfg      *Config
	settings *receiver.Settings
	logger   *zap.Logger

	// verifier, when non-nil, cryptographically verifies inbound API Key
	// Secrets on v2 endpoints. Resolved from host extensions at Start.
	verifier inboundVerifier

	// Consumers
	tracesConsumer  consumer.Traces
	metricsConsumer consumer.Metrics
	logsConsumer    consumer.Logs

	// Servers
	grpcServer *grpc.Server
	httpServer *http.Server

	// State
	mu      sync.RWMutex
	started bool

	// Metrics
	tracesReceived  atomic.Int64
	metricsReceived atomic.Int64
	logsReceived    atomic.Int64

	// Shared instance management
	shutdownWG sync.WaitGroup
}

var (
	// receiverInstance is a shared receiver instance for all signal types.
	receiverInstance     *tfoOTLPReceiver
	receiverInstanceLock sync.Mutex
)

// newTFOOTLPReceiver creates a new TFO OTLP receiver or returns an existing shared instance.
func newTFOOTLPReceiver(cfg *Config, set *receiver.Settings) (*tfoOTLPReceiver, error) {
	if cfg == nil {
		return nil, fmt.Errorf("tfootlpreceiver config cannot be nil")
	}
	if set == nil {
		return nil, fmt.Errorf("tfootlpreceiver settings cannot be nil")
	}
	if set.Logger == nil {
		return nil, fmt.Errorf("tfootlpreceiver settings.Logger cannot be nil")
	}
	receiverInstanceLock.Lock()
	defer receiverInstanceLock.Unlock()

	// If an instance exists and is already started, return it
	if receiverInstance != nil {
		receiverInstance.mu.RLock()
		started := receiverInstance.started
		receiverInstance.mu.RUnlock()

		if started {
			return receiverInstance, nil
		}

		// If not started yet, allow config update (useful for tests)
		receiverInstance.cfg = cfg
		receiverInstance.settings = set
		receiverInstance.logger = set.Logger
		return receiverInstance, nil
	}

	r := &tfoOTLPReceiver{
		cfg:      cfg,
		settings: set,
		logger:   set.Logger,
	}

	receiverInstance = r
	return r, nil
}

// registerTracesConsumer registers a traces consumer.
func (r *tfoOTLPReceiver) registerTracesConsumer(tc consumer.Traces) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tracesConsumer = tc
}

// registerMetricsConsumer registers a metrics consumer.
func (r *tfoOTLPReceiver) registerMetricsConsumer(mc consumer.Metrics) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.metricsConsumer = mc
}

// registerLogsConsumer registers a logs consumer.
func (r *tfoOTLPReceiver) registerLogsConsumer(lc consumer.Logs) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.logsConsumer = lc
}

// Start implements component.Component.
func (r *tfoOTLPReceiver) Start(ctx context.Context, host component.Host) error {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()

	// Resolve the optional inbound-secret verifier from host extensions.
	if err := r.resolveVerifier(host); err != nil {
		return err
	}

	// Start gRPC server if configured
	if r.cfg.Protocols.GRPC != nil {
		if err := r.startGRPC(ctx, host); err != nil {
			return err
		}
	}

	// Start HTTP server if configured
	if r.cfg.Protocols.HTTP != nil {
		if err := r.startHTTP(ctx, host); err != nil {
			return err
		}
	}

	r.logger.Info("TFO OTLP receiver started",
		zap.Bool("grpc_enabled", r.cfg.Protocols.GRPC != nil),
		zap.Bool("http_enabled", r.cfg.Protocols.HTTP != nil),
		zap.Bool("v2_endpoints", r.cfg.EnableV2Endpoints),
	)

	return nil
}

// resolveVerifier wires the optional inbound-secret verifier from a configured
// authenticator extension (v2_auth.authenticator). This is the recommended
// secure path for validate_secret: the extension holds the secret material and
// performs constant-time verification, so the receiver never stores secrets.
func (r *tfoOTLPReceiver) resolveVerifier(host component.Host) error {
	authID := r.cfg.V2Auth.Authenticator
	if authID == nil {
		return nil
	}
	if host == nil {
		return fmt.Errorf("tfootlpreceiver: v2_auth.authenticator %q configured but host provides no extensions", authID.String())
	}
	ext, ok := host.GetExtensions()[*authID]
	if !ok {
		return fmt.Errorf("tfootlpreceiver: v2_auth.authenticator extension %q not found among configured extensions", authID.String())
	}
	v, ok := ext.(inboundVerifier)
	if !ok {
		return fmt.Errorf("tfootlpreceiver: extension %q does not support inbound API key verification", authID.String())
	}
	r.verifier = v
	r.logger.Info("TFO OTLP v2 secret verification wired to authenticator extension",
		zap.String("authenticator", authID.String()),
	)
	return nil
}

// startGRPC starts the gRPC server. TLS and server-side auth are applied from
// the receiver's grpc protocol config (configgrpc.ServerConfig), so a `tls:`
// block or `auth:` extension in YAML is honored — this is the secure ingest
// gateway agents connect to by default.
func (r *tfoOTLPReceiver) startGRPC(ctx context.Context, host component.Host) error {
	endpoint := r.cfg.Protocols.GRPC.NetAddr.Endpoint
	if endpoint == "" {
		endpoint = DefaultGRPCEndpoint
	}

	var exts map[component.ID]component.Component
	if host != nil {
		exts = host.GetExtensions()
	}

	// ToServer applies TLS (grpc.Creds) and the auth interceptor from config.
	grpcServer, err := r.cfg.Protocols.GRPC.ToServer(ctx, exts, r.settings.TelemetrySettings)
	if err != nil {
		return fmt.Errorf("failed to build gRPC server: %w", err)
	}
	r.grpcServer = grpcServer

	// Register OTLP gRPC services
	ptraceotlp.RegisterGRPCServer(r.grpcServer, &traceServer{r: r})
	pmetricotlp.RegisterGRPCServer(r.grpcServer, &metricsServer{r: r})
	plogotlp.RegisterGRPCServer(r.grpcServer, &logsServer{r: r})

	lis, err := net.Listen("tcp", endpoint)
	if err != nil {
		return err
	}

	r.shutdownWG.Add(1)
	go func() {
		defer r.shutdownWG.Done()
		r.logger.Info("TFO OTLP gRPC server listening", zap.String("endpoint", endpoint))
		if err := r.grpcServer.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			r.logger.Error("gRPC server error", zap.Error(err))
		}
	}()

	return nil
}

// startHTTP starts the HTTP server with v1 and v2 endpoints. TLS and CORS are
// applied from the receiver's http protocol config (confighttp.ServerConfig),
// so a `tls:` block in YAML is honored.
func (r *tfoOTLPReceiver) startHTTP(ctx context.Context, host component.Host) error {
	endpoint := r.cfg.Protocols.HTTP.NetAddr.Endpoint
	if endpoint == "" {
		endpoint = DefaultHTTPEndpoint
	}

	mux := http.NewServeMux()

	// v1 endpoints (OTEL standard)
	tracesPath := r.cfg.Protocols.HTTP.TracesURLPath
	if tracesPath == "" {
		tracesPath = defaultTracesURLPath
	}
	metricsPath := r.cfg.Protocols.HTTP.MetricsURLPath
	if metricsPath == "" {
		metricsPath = defaultMetricsURLPath
	}
	logsPath := r.cfg.Protocols.HTTP.LogsURLPath
	if logsPath == "" {
		logsPath = defaultLogsURLPath
	}

	if r.cfg.DisableV1Endpoints {
		r.logger.Info("TFO OTLP HTTP v1 endpoints disabled (v2-only, authenticated ingest)")
	} else {
		mux.HandleFunc(tracesPath, r.handleTraces)
		mux.HandleFunc(metricsPath, r.handleMetrics)
		mux.HandleFunc(logsPath, r.handleLogs)

		r.logger.Info("TFO OTLP HTTP v1 endpoints registered (unauthenticated — do not expose publicly)",
			zap.String("traces", tracesPath),
			zap.String("metrics", metricsPath),
			zap.String("logs", logsPath),
		)
	}

	// v2 endpoints (TFO Platform) - served on same port
	if r.cfg.EnableV2Endpoints {
		mux.HandleFunc("/v2/traces", r.handleTraces)
		mux.HandleFunc("/v2/metrics", r.handleMetrics)
		mux.HandleFunc("/v2/logs", r.handleLogs)

		r.logger.Info("TFO OTLP HTTP v2 endpoints registered",
			zap.String("traces", "/v2/traces"),
			zap.String("metrics", "/v2/metrics"),
			zap.String("logs", "/v2/logs"),
		)
	}

	var exts map[component.ID]component.Component
	if host != nil {
		exts = host.GetExtensions()
	}

	// Ensure the listen address from NetAddr is honored by ToListener.
	r.cfg.Protocols.HTTP.NetAddr.Endpoint = endpoint

	// ToServer applies TLS config, CORS, auth and body-size limits from config.
	httpServer, err := r.cfg.Protocols.HTTP.ToServer(ctx, exts, r.settings.TelemetrySettings, mux)
	if err != nil {
		return fmt.Errorf("failed to build HTTP server: %w", err)
	}
	r.httpServer = httpServer

	// ToListener wraps the listener with TLS when a tls: block is configured.
	lis, err := r.cfg.Protocols.HTTP.ToListener(ctx)
	if err != nil {
		return fmt.Errorf("failed to create HTTP listener: %w", err)
	}

	r.shutdownWG.Add(1)
	go func() {
		defer r.shutdownWG.Done()
		r.logger.Info("TFO OTLP HTTP server listening", zap.String("endpoint", endpoint))
		if err := r.httpServer.Serve(lis); err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.logger.Error("HTTP server error", zap.Error(err))
		}
	}()

	return nil
}

// Shutdown implements component.Component.
func (r *tfoOTLPReceiver) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	if !r.started {
		r.mu.Unlock()
		return nil
	}
	r.started = false
	r.mu.Unlock()

	if r.grpcServer != nil {
		r.grpcServer.GracefulStop()
	}

	if r.httpServer != nil {
		shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := r.httpServer.Shutdown(shutdownCtx); err != nil {
			r.logger.Error("HTTP server shutdown error", zap.Error(err))
		}
	}

	r.shutdownWG.Wait()

	// Clear shared instance
	receiverInstanceLock.Lock()
	receiverInstance = nil
	receiverInstanceLock.Unlock()

	r.logger.Info("TFO OTLP receiver stopped",
		zap.Int64("traces_received", r.tracesReceived.Load()),
		zap.Int64("metrics_received", r.metricsReceived.Load()),
		zap.Int64("logs_received", r.logsReceived.Load()),
	)

	return nil
}

// =============================================================================
// gRPC Service Implementations
// =============================================================================

type traceServer struct {
	ptraceotlp.UnimplementedGRPCServer
	r *tfoOTLPReceiver
}

func (s *traceServer) Export(ctx context.Context, req ptraceotlp.ExportRequest) (ptraceotlp.ExportResponse, error) {
	td := req.Traces()
	spanCount := td.SpanCount()
	s.r.tracesReceived.Add(int64(spanCount))

	s.r.logger.Debug("Received traces via gRPC",
		zap.Int("span_count", spanCount),
		zap.Int("resource_spans", td.ResourceSpans().Len()),
	)

	if s.r.tracesConsumer != nil {
		if err := s.r.tracesConsumer.ConsumeTraces(ctx, td); err != nil {
			s.r.logger.Error("Failed to consume traces", zap.Error(err))
			return ptraceotlp.NewExportResponse(), err
		}
	}

	return ptraceotlp.NewExportResponse(), nil
}

type metricsServer struct {
	pmetricotlp.UnimplementedGRPCServer
	r *tfoOTLPReceiver
}

func (s *metricsServer) Export(ctx context.Context, req pmetricotlp.ExportRequest) (pmetricotlp.ExportResponse, error) {
	md := req.Metrics()
	dataPointCount := md.DataPointCount()
	s.r.metricsReceived.Add(int64(dataPointCount))

	s.r.logger.Debug("Received metrics via gRPC",
		zap.Int("data_point_count", dataPointCount),
		zap.Int("resource_metrics", md.ResourceMetrics().Len()),
	)

	if s.r.metricsConsumer != nil {
		if err := s.r.metricsConsumer.ConsumeMetrics(ctx, md); err != nil {
			s.r.logger.Error("Failed to consume metrics", zap.Error(err))
			return pmetricotlp.NewExportResponse(), err
		}
	}

	return pmetricotlp.NewExportResponse(), nil
}

type logsServer struct {
	plogotlp.UnimplementedGRPCServer
	r *tfoOTLPReceiver
}

func (s *logsServer) Export(ctx context.Context, req plogotlp.ExportRequest) (plogotlp.ExportResponse, error) {
	ld := req.Logs()
	logRecordCount := ld.LogRecordCount()
	s.r.logsReceived.Add(int64(logRecordCount))

	s.r.logger.Debug("Received logs via gRPC",
		zap.Int("log_record_count", logRecordCount),
		zap.Int("resource_logs", ld.ResourceLogs().Len()),
	)

	if s.r.logsConsumer != nil {
		if err := s.r.logsConsumer.ConsumeLogs(ctx, ld); err != nil {
			s.r.logger.Error("Failed to consume logs", zap.Error(err))
			return plogotlp.NewExportResponse(), err
		}
	}

	return plogotlp.NewExportResponse(), nil
}

// =============================================================================
// HTTP Handlers
// =============================================================================

// TFO Authentication Headers
const (
	headerKeyID       = "X-TelemetryFlow-Key-ID"
	headerKeySecret   = "X-TelemetryFlow-Key-Secret"
	headerCollectorID = "X-TelemetryFlow-Collector-ID"
	headerAgentID     = "X-TelemetryFlow-Agent-ID"
)

// isV2Endpoint checks if the request path is a v2 endpoint.
func isV2Endpoint(path string) bool {
	return path == "/v2/traces" || path == "/v2/metrics" || path == "/v2/logs"
}

// getIdentityHeader returns the agent or collector identity from request headers.
// The TFO-Agent sends X-TelemetryFlow-Agent-ID while older clients use
// X-TelemetryFlow-Collector-ID. Both are accepted for compatibility.
func getIdentityHeader(req *http.Request) string {
	if id := req.Header.Get(headerAgentID); id != "" {
		return id
	}
	return req.Header.Get(headerCollectorID)
}

// readRequestBody reads the HTTP request body, transparently decompressing
// gzip-encoded payloads. The TFO-Agent's OTLPLogBridge always gzip-compresses
// log requests, and the OTel SDK exporters may negotiate gzip for metrics and
// traces. This helper ensures all handlers handle Content-Encoding: gzip.
func readRequestBody(req *http.Request) ([]byte, error) {
	defer func() { _ = req.Body.Close() }()

	if strings.EqualFold(req.Header.Get("Content-Encoding"), "gzip") {
		gzReader, err := gzip.NewReader(req.Body)
		if err != nil {
			return nil, fmt.Errorf("failed to create gzip reader: %w", err)
		}
		defer func() { _ = gzReader.Close() }()
		return io.ReadAll(gzReader)
	}

	return io.ReadAll(req.Body)
}

// validateV2Auth validates TFO authentication for v2 endpoints.
// Returns true if auth is valid, false otherwise.
func (r *tfoOTLPReceiver) validateV2Auth(w http.ResponseWriter, req *http.Request) bool {
	// Skip auth if not required
	if !r.cfg.V2Auth.Required {
		return true
	}

	keyID := req.Header.Get(headerKeyID)
	keySecret := req.Header.Get(headerKeySecret)

	// Check if API Key ID is present
	if keyID == "" {
		r.logger.Warn("v2 endpoint access denied: missing API Key ID",
			zap.String("path", req.URL.Path),
			zap.String("remote_addr", req.RemoteAddr),
		)
		http.Error(w, `{"error": "missing TelemetryFlow API Key ID"}`, http.StatusUnauthorized)
		return false
	}

	// Validate API Key ID format (should start with tfk_)
	if len(keyID) < 4 || keyID[:4] != "tfk_" {
		r.logger.Warn("v2 endpoint access denied: invalid API Key ID format",
			zap.String("path", req.URL.Path),
			zap.String("remote_addr", req.RemoteAddr),
		)
		http.Error(w, `{"error": "invalid TelemetryFlow API Key ID format (expected tfk_xxx)"}`, http.StatusUnauthorized)
		return false
	}

	// Check against valid API Key IDs if configured
	if len(r.cfg.V2Auth.ValidAPIKeyIDs) > 0 {
		valid := false
		for _, validID := range r.cfg.V2Auth.ValidAPIKeyIDs {
			if keyID == validID {
				valid = true
				break
			}
		}
		if !valid {
			r.logger.Warn("v2 endpoint access denied: API Key ID not in allowed list",
				zap.String("path", req.URL.Path),
				zap.String("key_id", keyID),
				zap.String("remote_addr", req.RemoteAddr),
			)
			http.Error(w, `{"error": "API Key ID not authorized"}`, http.StatusForbidden)
			return false
		}
	}

	// Validate secret if required
	if r.cfg.V2Auth.ValidateSecret {
		if keySecret == "" {
			r.logger.Warn("v2 endpoint access denied: missing API Key Secret",
				zap.String("path", req.URL.Path),
				zap.String("remote_addr", req.RemoteAddr),
			)
			http.Error(w, `{"error": "missing TelemetryFlow API Key Secret"}`, http.StatusUnauthorized)
			return false
		}

		// Validate API Key Secret format (should start with tfs_)
		if len(keySecret) < 4 || keySecret[:4] != "tfs_" {
			r.logger.Warn("v2 endpoint access denied: invalid API Key Secret format",
				zap.String("path", req.URL.Path),
				zap.String("remote_addr", req.RemoteAddr),
			)
			http.Error(w, `{"error": "invalid TelemetryFlow API Key Secret format (expected tfs_xxx)"}`, http.StatusUnauthorized)
			return false
		}

		// Cryptographically verify the secret via the wired authenticator
		// extension (constant-time comparison). This is the real secret check:
		// a well-formed but incorrect secret is rejected.
		if r.verifier != nil {
			if !r.verifier.VerifyInbound(keyID, keySecret) {
				r.logger.Warn("v2 endpoint access denied: API Key Secret verification failed",
					zap.String("path", req.URL.Path),
					zap.String("key_id", keyID),
					zap.String("remote_addr", req.RemoteAddr),
				)
				http.Error(w, `{"error": "invalid TelemetryFlow API credentials"}`, http.StatusUnauthorized)
				return false
			}
		} else {
			// validate_secret is on but no authenticator extension is wired:
			// only presence/format are enforced. Warn so operators wire one.
			r.logger.Warn("validate_secret enabled but no authenticator extension wired; "+
				"API Key Secret is not cryptographically verified — set v2_auth.authenticator",
				zap.String("path", req.URL.Path),
			)
		}
	}

	r.logger.Debug("v2 endpoint auth validated",
		zap.String("path", req.URL.Path),
		zap.String("key_id", keyID),
		zap.String("collector_id", getIdentityHeader(req)),
	)

	return true
}

func (r *tfoOTLPReceiver) handleTraces(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Validate v2 authentication if this is a v2 endpoint
	if isV2Endpoint(req.URL.Path) && !r.validateV2Auth(w, req) {
		return
	}

	body, err := readRequestBody(req)
	if err != nil {
		r.logger.Error("Failed to read request body", zap.Error(err))
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}

	contentType := req.Header.Get("Content-Type")
	exportReq := ptraceotlp.NewExportRequest()

	var unmarshalErr error
	if contentType == "application/json" {
		unmarshalErr = exportReq.UnmarshalJSON(body)
	} else {
		unmarshalErr = exportReq.UnmarshalProto(body)
	}

	if unmarshalErr != nil {
		r.logger.Error("Failed to unmarshal traces", zap.Error(unmarshalErr), zap.String("content_type", contentType))
		http.Error(w, "Failed to unmarshal traces", http.StatusBadRequest)
		return
	}

	td := exportReq.Traces()
	spanCount := td.SpanCount()
	r.tracesReceived.Add(int64(spanCount))

	isV2 := isV2Endpoint(req.URL.Path)
	r.logger.Debug("Received traces via HTTP",
		zap.Int("span_count", spanCount),
		zap.String("path", req.URL.Path),
		zap.Bool("v2_endpoint", isV2),
	)

	if r.tracesConsumer != nil {
		if err := r.tracesConsumer.ConsumeTraces(req.Context(), td); err != nil {
			r.logger.Error("Failed to consume traces", zap.Error(err))
			http.Error(w, "Failed to process traces", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}

func (r *tfoOTLPReceiver) handleMetrics(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Validate v2 authentication if this is a v2 endpoint
	if isV2Endpoint(req.URL.Path) && !r.validateV2Auth(w, req) {
		return
	}

	body, err := readRequestBody(req)
	if err != nil {
		r.logger.Error("Failed to read request body", zap.Error(err))
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}

	contentType := req.Header.Get("Content-Type")
	exportReq := pmetricotlp.NewExportRequest()

	var unmarshalErr error
	if contentType == "application/json" {
		unmarshalErr = exportReq.UnmarshalJSON(body)
	} else {
		unmarshalErr = exportReq.UnmarshalProto(body)
	}

	if unmarshalErr != nil {
		r.logger.Error("Failed to unmarshal metrics", zap.Error(unmarshalErr), zap.String("content_type", contentType))
		http.Error(w, "Failed to unmarshal metrics", http.StatusBadRequest)
		return
	}

	md := exportReq.Metrics()
	dataPointCount := md.DataPointCount()
	r.metricsReceived.Add(int64(dataPointCount))

	isV2 := isV2Endpoint(req.URL.Path)
	r.logger.Debug("Received metrics via HTTP",
		zap.Int("data_point_count", dataPointCount),
		zap.String("path", req.URL.Path),
		zap.Bool("v2_endpoint", isV2),
	)

	if r.metricsConsumer != nil {
		if err := r.metricsConsumer.ConsumeMetrics(req.Context(), md); err != nil {
			r.logger.Error("Failed to consume metrics", zap.Error(err))
			http.Error(w, "Failed to process metrics", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}

func (r *tfoOTLPReceiver) handleLogs(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Validate v2 authentication if this is a v2 endpoint
	if isV2Endpoint(req.URL.Path) && !r.validateV2Auth(w, req) {
		return
	}

	body, err := readRequestBody(req)
	if err != nil {
		r.logger.Error("Failed to read request body", zap.Error(err))
		http.Error(w, "Failed to read body", http.StatusBadRequest)
		return
	}

	contentType := req.Header.Get("Content-Type")
	exportReq := plogotlp.NewExportRequest()

	var unmarshalErr error
	if contentType == "application/json" {
		unmarshalErr = exportReq.UnmarshalJSON(body)
	} else {
		unmarshalErr = exportReq.UnmarshalProto(body)
	}

	if unmarshalErr != nil {
		r.logger.Error("Failed to unmarshal logs", zap.Error(unmarshalErr), zap.String("content_type", contentType))
		http.Error(w, "Failed to unmarshal logs", http.StatusBadRequest)
		return
	}

	ld := exportReq.Logs()
	logRecordCount := ld.LogRecordCount()
	r.logsReceived.Add(int64(logRecordCount))

	isV2 := isV2Endpoint(req.URL.Path)
	r.logger.Debug("Received logs via HTTP",
		zap.Int("log_record_count", logRecordCount),
		zap.String("path", req.URL.Path),
		zap.Bool("v2_endpoint", isV2),
	)

	if r.logsConsumer != nil {
		if err := r.logsConsumer.ConsumeLogs(req.Context(), ld); err != nil {
			r.logger.Error("Failed to consume logs", zap.Error(err))
			http.Error(w, "Failed to process logs", http.StatusInternalServerError)
			return
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{}`))
}
