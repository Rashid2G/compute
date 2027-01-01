package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Attr is a structured key-value attribute attached to a Span.
type Attr struct {
	Key   string
	Value any
}

// String returns a string Attr.
func String(k, v string) Attr { return Attr{Key: k, Value: v} }

// Int64 returns an int64 Attr.
func Int64(k string, v int64) Attr { return Attr{Key: k, Value: v} }

// Bool returns a bool Attr.
func Bool(k string, v bool) Attr { return Attr{Key: k, Value: v} }

// Float64 returns a float64 Attr.
func Float64(k string, v float64) Attr { return Attr{Key: k, Value: v} }

// Tracer starts spans for distributed tracing.
type Tracer interface {
	Start(ctx context.Context, name string, attrs ...Attr) (context.Context, Span)
}

// Span represents a single timed operation within a trace.
type Span interface {
	SetAttr(k string, v any)
	RecordError(err error)
	End()
}

// NoopTracer is a zero-cost Tracer that discards all spans.
type NoopTracer struct{}

// Start implements Tracer without allocating span state.
func (NoopTracer) Start(ctx context.Context, _ string, _ ...Attr) (context.Context, Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	return ctx, noopSpan{}
}

type noopSpan struct{}

func (noopSpan) SetAttr(string, any) {}
func (noopSpan) RecordError(error)   {}
func (noopSpan) End()                {}

type spanMeta struct {
	traceID string
	spanID  string
}

type activeSpanKey struct{}

func newID(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// RecordedSpan captures the full lifecycle of a span recorded by RecordingTracer.
type RecordedSpan struct {
	Name         string
	TraceID      string
	SpanID       string
	ParentSpanID string
	StartTime    time.Time
	EndTime      time.Time
	Ended        bool
	Attrs        map[string]any
	Errors       []string
}

// RecordingTracer is a thread-safe in-memory Tracer intended for unit and integration tests.
type RecordingTracer struct {
	mu    sync.Mutex
	spans []*RecordedSpan
}

// NewRecordingTracer returns an empty RecordingTracer.
func NewRecordingTracer() *RecordingTracer {
	return &RecordingTracer{}
}

// Start begins a new recorded span linked to any active parent span on ctx.
func (t *RecordingTracer) Start(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	var traceID, parentID string
	if parent, ok := ctx.Value(activeSpanKey{}).(spanMeta); ok {
		traceID = parent.traceID
		parentID = parent.spanID
	} else {
		traceID = newID(16)
	}
	spanID := newID(8)

	rec := &RecordedSpan{
		Name:         name,
		TraceID:      traceID,
		SpanID:       spanID,
		ParentSpanID: parentID,
		StartTime:    time.Now(),
		Attrs:        make(map[string]any, len(attrs)),
	}
	for _, a := range attrs {
		rec.Attrs[a.Key] = a.Value
	}

	t.mu.Lock()
	t.spans = append(t.spans, rec)
	t.mu.Unlock()

	ctx = context.WithValue(ctx, activeSpanKey{}, spanMeta{traceID: traceID, spanID: spanID})
	return ctx, &recordingSpan{tracer: t, rec: rec}
}

// Spans returns a snapshot copy of all recorded spans.
func (t *RecordingTracer) Spans() []RecordedSpan {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]RecordedSpan, len(t.spans))
	for i, s := range t.spans {
		attrs := make(map[string]any, len(s.Attrs))
		for k, v := range s.Attrs {
			attrs[k] = v
		}
		errs := make([]string, len(s.Errors))
		copy(errs, s.Errors)
		out[i] = RecordedSpan{
			Name:         s.Name,
			TraceID:      s.TraceID,
			SpanID:       s.SpanID,
			ParentSpanID: s.ParentSpanID,
			StartTime:    s.StartTime,
			EndTime:      s.EndTime,
			Ended:        s.Ended,
			Attrs:        attrs,
			Errors:       errs,
		}
	}
	return out
}

// Reset clears all recorded spans.
func (t *RecordingTracer) Reset() {
	t.mu.Lock()
	t.spans = nil
	t.mu.Unlock()
}

type recordingSpan struct {
	tracer *RecordingTracer
	rec    *RecordedSpan
}

func (s *recordingSpan) SetAttr(k string, v any) {
	s.tracer.mu.Lock()
	s.rec.Attrs[k] = v
	s.tracer.mu.Unlock()
}

func (s *recordingSpan) RecordError(err error) {
	if err == nil {
		return
	}
	s.tracer.mu.Lock()
	s.rec.Errors = append(s.rec.Errors, err.Error())
	s.tracer.mu.Unlock()
}

func (s *recordingSpan) End() {
	s.tracer.mu.Lock()
	if !s.rec.Ended {
		s.rec.Ended = true
		s.rec.EndTime = time.Now()
	}
	s.tracer.mu.Unlock()
}

// OTLPConfig configures OTLPExporterHook for HTTP JSON OTLP/v1/traces export.
type OTLPConfig struct {
	// Endpoint is the full OTLP HTTP traces URL (e.g. "http://collector:4318/v1/traces").
	// When empty, OTLPExporterHook behaves as a no-op.
	Endpoint string
	// ServiceName sets the OTLP resource attribute service.name (defaults to "compute").
	ServiceName string
	// Headers are optional HTTP headers sent on export requests (e.g. Authorization).
	Headers map[string]string
	// BatchSize triggers an export when the buffered span count reaches this limit (defaults to 64).
	BatchSize int
	// HTTPClient overrides the HTTP client used for exports.
	HTTPClient *http.Client
}

// OTLPExporterHook is a lightweight stdlib-only HTTP JSON OTLP/v1/traces Tracer.
// It is a no-op when Endpoint is empty.
type OTLPExporterHook struct {
	endpoint    string
	serviceName string
	headers     map[string]string
	batchSize   int
	client      *http.Client

	mu        sync.Mutex
	batch     []otlpSpan
	exportSem chan struct{}
}

// NewOTLPExporterHook returns an OTLPExporterHook configured from cfg.
func NewOTLPExporterHook(cfg OTLPConfig) *OTLPExporterHook {
	svc := cfg.ServiceName
	if svc == "" {
		svc = "compute"
	}
	batchSize := cfg.BatchSize
	if batchSize <= 0 {
		batchSize = 64
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	var headers map[string]string
	if len(cfg.Headers) > 0 {
		headers = make(map[string]string, len(cfg.Headers))
		for k, v := range cfg.Headers {
			headers[k] = v
		}
	}
	return &OTLPExporterHook{
		endpoint:    cfg.Endpoint,
		serviceName: svc,
		headers:     headers,
		batchSize:   batchSize,
		client:      client,
		exportSem:   make(chan struct{}, 4),
	}
}

// Start begins a span. If no endpoint is configured, it behaves identically to NoopTracer.
func (h *OTLPExporterHook) Start(ctx context.Context, name string, attrs ...Attr) (context.Context, Span) {
	if ctx == nil {
		ctx = context.Background()
	}
	if h == nil || h.endpoint == "" {
		return ctx, noopSpan{}
	}
	var traceID, parentID string
	if parent, ok := ctx.Value(activeSpanKey{}).(spanMeta); ok {
		traceID = parent.traceID
		parentID = parent.spanID
	} else {
		traceID = newID(16)
	}
	spanID := newID(8)

	s := &otlpActiveSpan{
		hook:      h,
		traceID:   traceID,
		spanID:    spanID,
		parentID:  parentID,
		name:      name,
		startTime: time.Now(),
		attrs:     make(map[string]any, len(attrs)),
	}
	for _, a := range attrs {
		s.attrs[a.Key] = a.Value
	}
	ctx = context.WithValue(ctx, activeSpanKey{}, spanMeta{traceID: traceID, spanID: spanID})
	return ctx, s
}

// Flush sends all buffered spans to the configured OTLP endpoint as HTTP JSON.
func (h *OTLPExporterHook) Flush(ctx context.Context) error {
	if h == nil || h.endpoint == "" {
		return nil
	}
	h.mu.Lock()
	if len(h.batch) == 0 {
		h.mu.Unlock()
		return nil
	}
	spans := h.batch
	h.batch = nil
	h.mu.Unlock()

	return h.send(ctx, spans)
}

func (h *OTLPExporterHook) enqueue(s otlpSpan) {
	var toSend []otlpSpan
	h.mu.Lock()
	h.batch = append(h.batch, s)
	if len(h.batch) >= h.batchSize {
		toSend = h.batch
		h.batch = nil
	}
	h.mu.Unlock()
	if len(toSend) > 0 {
		// Dispatch asynchronously with bounded concurrency so span.End() never
		// blocks hot request paths if the OTLP collector stalls.
		select {
		case h.exportSem <- struct{}{}:
			go func(spans []otlpSpan) {
				defer func() { <-h.exportSem }()
				_ = h.send(context.Background(), spans)
			}(toSend)
		default:
			// Drop batch when export queue is saturated rather than blocking or growing unboundedly.
		}
	}
}

func (h *OTLPExporterHook) send(ctx context.Context, spans []otlpSpan) error {
	payload := otlpExportRequest{
		ResourceSpans: []otlpResourceSpans{
			{
				Resource: otlpResource{
					Attributes: []otlpKeyValue{toOTLPKV("service.name", h.serviceName)},
				},
				ScopeSpans: []otlpScopeSpans{
					{
						Scope: otlpScope{Name: "github.com/Rashid2G/compute/internal/telemetry"},
						Spans: spans,
					},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range h.headers {
		req.Header.Set(k, v)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("telemetry: OTLP export returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type otlpActiveSpan struct {
	hook      *OTLPExporterHook
	mu        sync.Mutex
	traceID   string
	spanID    string
	parentID  string
	name      string
	startTime time.Time
	attrs     map[string]any
	hasErr    bool
	errMsg    string
	ended     bool
}

func (s *otlpActiveSpan) SetAttr(k string, v any) {
	s.mu.Lock()
	s.attrs[k] = v
	s.mu.Unlock()
}

func (s *otlpActiveSpan) RecordError(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.hasErr = true
	s.errMsg = err.Error()
	s.mu.Unlock()
}

func (s *otlpActiveSpan) End() {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		return
	}
	s.ended = true
	endTime := time.Now()
	attrs := make([]otlpKeyValue, 0, len(s.attrs))
	for k, v := range s.attrs {
		attrs = append(attrs, toOTLPKV(k, v))
	}
	status := otlpStatus{Code: 1} // OK
	if s.hasErr {
		status = otlpStatus{Code: 2, Message: s.errMsg} // ERROR
	}
	span := otlpSpan{
		TraceID:           s.traceID,
		SpanID:            s.spanID,
		ParentSpanID:      s.parentID,
		Name:              s.name,
		StartTimeUnixNano: strconv.FormatInt(s.startTime.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(endTime.UnixNano(), 10),
		Attributes:        attrs,
		Status:            status,
	}
	s.mu.Unlock()

	s.hook.enqueue(span)
}

type otlpExportRequest struct {
	ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
}

type otlpResourceSpans struct {
	Resource   otlpResource     `json:"resource"`
	ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
}

type otlpResource struct {
	Attributes []otlpKeyValue `json:"attributes"`
}

type otlpScopeSpans struct {
	Scope otlpScope  `json:"scope"`
	Spans []otlpSpan `json:"spans"`
}

type otlpScope struct {
	Name string `json:"name"`
}

type otlpSpan struct {
	TraceID           string         `json:"traceId"`
	SpanID            string         `json:"spanId"`
	ParentSpanID      string         `json:"parentSpanId,omitempty"`
	Name              string         `json:"name"`
	StartTimeUnixNano string         `json:"startTimeUnixNano"`
	EndTimeUnixNano   string         `json:"endTimeUnixNano"`
	Attributes        []otlpKeyValue `json:"attributes,omitempty"`
	Status            otlpStatus     `json:"status"`
}

type otlpStatus struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type otlpKeyValue struct {
	Key   string       `json:"key"`
	Value otlpAnyValue `json:"value"`
}

type otlpAnyValue struct {
	StringValue *string  `json:"stringValue,omitempty"`
	IntValue    *string  `json:"intValue,omitempty"`
	BoolValue   *bool    `json:"boolValue,omitempty"`
	DoubleValue *float64 `json:"doubleValue,omitempty"`
}

func toOTLPKV(k string, v any) otlpKeyValue {
	var val otlpAnyValue
	switch tv := v.(type) {
	case string:
		val.StringValue = &tv
	case bool:
		val.BoolValue = &tv
	case int:
		s := strconv.Itoa(tv)
		val.IntValue = &s
	case int64:
		s := strconv.FormatInt(tv, 10)
		val.IntValue = &s
	case float64:
		val.DoubleValue = &tv
	default:
		s := fmt.Sprint(tv)
		val.StringValue = &s
	}
	return otlpKeyValue{Key: k, Value: val}
}
