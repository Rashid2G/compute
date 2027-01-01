package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLoggerCorrelationAndFormats(t *testing.T) {
	var buf bytes.Buffer
	logger := NewLogger(LogConfig{
		Format: "json",
		Level:  "info",
		Writer: &buf,
	})

	ctx := WithCorrelation(context.Background(), Correlation{
		RequestID:  "req-123",
		TenantID:   "ten-abc",
		ResourceID: "sbx-456",
		Generation: 3,
		NodeID:     "nod-1",
	})

	// Debug message should be filtered at info level.
	LoggerFromContext(ctx, logger).Debug("ignored")
	if buf.Len() != 0 {
		t.Fatalf("expected debug log to be filtered, got %q", buf.String())
	}

	LoggerFromContext(ctx, logger).Info("reconciled")

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("invalid json log: %v (%s)", err, buf.String())
	}
	if entry["msg"] != "reconciled" {
		t.Fatalf("unexpected msg: %v", entry["msg"])
	}
	if entry["request_id"] != "req-123" || entry["tenant_id"] != "ten-abc" ||
		entry["resource_id"] != "sbx-456" || entry["node_id"] != "nod-1" {
		t.Fatalf("missing correlation fields: %+v", entry)
	}
	if entry["generation"] != float64(3) {
		t.Fatalf("unexpected generation: %v", entry["generation"])
	}

	// Merge overrides only provided fields.
	ctx2 := WithCorrelation(ctx, Correlation{ResourceID: "sbx-789"})
	got := CorrelationFromContext(ctx2)
	if got.RequestID != "req-123" || got.ResourceID != "sbx-789" || got.Generation != 3 {
		t.Fatalf("unexpected merged correlation: %+v", got)
	}

	// Text format sanity check.
	buf.Reset()
	textLogger := NewLogger(LogConfig{Format: "text", Level: "debug", Writer: &buf})
	LoggerFromContext(ctx2, textLogger).Debug("hello")
	out := buf.String()
	if !strings.Contains(out, "hello") || !strings.Contains(out, "resource_id=sbx-789") {
		t.Fatalf("unexpected text log output: %q", out)
	}
}

func TestRegistryConcurrentAndPrometheusExposition(t *testing.T) {
	reg := NewRegistry()
	cm := NewComputeMetrics(reg)

	// Verify escaping and arbitrary label sets.
	cm.HTTPRequestsTotal.Inc("GET", `/api/v1/sandboxes?x="a\b"`, "200")
	cm.SchedulerQueueDepth.Set(7, "ten-1")
	cm.NodeAllocatable.Set(4000, "nod-1", "milli_vcpu")
	cm.NodeAllocated.Set(1000, "nod-1", "milli_vcpu")
	cm.ReconcileTotal.Inc("sandbox", "ok")
	cm.NodeLinkConnectedNodes.Set(2, "ws")
	cm.NodeLinkStreamsActive.Set(5, "exec")
	cm.StoreOCCConflictsTotal.Inc("sandbox")
	cm.StoreTxDurationSeconds.Observe(0.02, "write")
	cm.ReconcileDurationSeconds.Observe(0.15, "sandbox")
	cm.SchedulerBindTotal.Inc("bound", "sandbox")

	// Concurrent updates under -race.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				cm.HTTPRequestsTotal.Inc("POST", "/api/v1/sandboxes", "201")
				cm.HTTPRequestDurationSeconds.Observe(0.03, "POST", "/api/v1/sandboxes")
				cm.SchedulerQueueDepth.WithLabelValues("ten-2").Add(1)
			}
		}()
	}
	wg.Wait()

	// Serve via http.Handler and verify content type and body.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	reg.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); ct != PrometheusContentType {
		t.Fatalf("expected Content-Type %q, got %q", PrometheusContentType, ct)
	}

	body := rr.Body.String()
	expectedMetrics := []string{
		"compute_http_requests_total",
		"compute_http_request_duration_seconds",
		"compute_scheduler_bind_total",
		"compute_scheduler_queue_depth",
		"compute_node_allocatable",
		"compute_node_allocated",
		"compute_reconcile_total",
		"compute_reconcile_duration_seconds",
		"compute_nodelink_connected_nodes",
		"compute_nodelink_streams_active",
		"compute_store_tx_duration_seconds",
		"compute_store_occ_conflicts_total",
	}
	for _, m := range expectedMetrics {
		if !strings.Contains(body, "# TYPE "+m+" ") {
			t.Errorf("missing # TYPE line for %s", m)
		}
	}

	// Verify escaped label value.
	if !strings.Contains(body, `route="/api/v1/sandboxes?x=\"a\\b\""`) {
		t.Errorf("label escaping missing in exposition:\n%s", body)
	}
	// Verify concurrent counter total (8 * 200 = 1600).
	if !strings.Contains(body, `compute_http_requests_total{method="POST",route="/api/v1/sandboxes",status="201"} 1600`) {
		t.Errorf("unexpected concurrent counter value in exposition:\n%s", body)
	}
	// Verify deterministic output across repeated renders.
	if body != reg.Render() {
		t.Fatalf("exposition is not deterministic")
	}
}

func TestTracers(t *testing.T) {
	// NoopTracer sanity.
	var noop NoopTracer
	ctx, ns := noop.Start(context.Background(), "noop", String("k", "v"))
	ns.SetAttr("a", 1)
	ns.RecordError(errors.New("ignored"))
	ns.End()

	// RecordingTracer parent/child lifecycle.
	rt := NewRecordingTracer()
	pctx, parent := rt.Start(ctx, "parent", String("component", "apiserver"))
	parent.SetAttr("status", 200)
	_, child := rt.Start(pctx, "child", Int64("generation", 2))
	child.RecordError(errors.New("boom"))
	child.End()
	parent.End()

	spans := rt.Spans()
	if len(spans) != 2 {
		t.Fatalf("expected 2 spans, got %d", len(spans))
	}
	p, c := spans[0], spans[1]
	if !p.Ended || !c.Ended {
		t.Fatalf("expected both spans ended")
	}
	if p.TraceID == "" || p.TraceID != c.TraceID {
		t.Fatalf("expected matching trace IDs, got %q vs %q", p.TraceID, c.TraceID)
	}
	if c.ParentSpanID != p.SpanID {
		t.Fatalf("expected child parentSpanID %q, got %q", p.SpanID, c.ParentSpanID)
	}
	if len(c.Errors) != 1 || c.Errors[0] != "boom" {
		t.Fatalf("unexpected child errors: %v", c.Errors)
	}
	rt.Reset()
	if len(rt.Spans()) != 0 {
		t.Fatalf("expected spans cleared after Reset")
	}

	// OTLPExporterHook no-op when endpoint is empty.
	emptyHook := NewOTLPExporterHook(OTLPConfig{})
	_, hs := emptyHook.Start(context.Background(), "noop")
	hs.End()
	if err := emptyHook.Flush(context.Background()); err != nil {
		t.Fatalf("unexpected error flushing empty OTLP hook: %v", err)
	}

	// OTLPExporterHook posts valid JSON batch when endpoint is configured.
	var received []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		received = buf.Bytes()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	hook := NewOTLPExporterHook(OTLPConfig{
		Endpoint:    srv.URL,
		ServiceName: "computed",
		BatchSize:   10,
	})
	_, sp := hook.Start(context.Background(), "bind", String("node_id", "nod-1"))
	sp.End()
	if err := hook.Flush(context.Background()); err != nil {
		t.Fatalf("OTLP flush failed: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal(received, &payload); err != nil {
		t.Fatalf("invalid OTLP JSON: %v (%s)", err, string(received))
	}
	if !strings.Contains(string(received), `"name":"bind"`) {
		t.Fatalf("expected span name in OTLP payload: %s", string(received))
	}
}

func TestMetricsNaNGuardAndNonBlockingOTLPExport(t *testing.T) {
	reg := NewRegistry()
	gv := reg.NewGaugeVec("test_gauge", "help", "k")
	hv := reg.NewHistogramVec("test_hist", "help", DefaultBuckets, "k")

	gv.Set(42, "a")
	gv.Set(math.NaN(), "a")
	gv.WithLabelValues("a").Add(math.NaN())
	if got := gv.WithLabelValues("a").Value(); got != 42 {
		t.Fatalf("gauge poisoned by NaN: got %v want 42", got)
	}

	hv.Observe(0.5, "a")
	hv.Observe(math.NaN(), "a")
	rendered := reg.Render()
	if strings.Contains(rendered, "NaN") {
		t.Fatalf("histogram or gauge rendered NaN:\n%s", rendered)
	}

	// Stalled OTLP collector must not block span.End() when batch triggers async export.
	unblock := make(chan struct{})
	stalledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-unblock:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(unblock)
		stalledSrv.Close()
	}()

	hook := NewOTLPExporterHook(OTLPConfig{
		Endpoint:   stalledSrv.URL,
		BatchSize:  1,
		HTTPClient: &http.Client{Timeout: 2 * time.Second},
	})
	start := time.Now()
	_, sp := hook.Start(context.Background(), "fast-op")
	sp.End()
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("span.End() blocked on stalled OTLP collector for %v", elapsed)
	}
}
