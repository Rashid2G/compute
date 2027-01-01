package telemetry

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// PrometheusContentType is the standard text exposition format content type (v0.0.4).
const PrometheusContentType = "text/plain; version=0.0.4; charset=utf-8"

// DefaultBuckets are the default histogram buckets in seconds.
var DefaultBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

type metricFamily interface {
	metricName() string
	metricHelp() string
	metricType() string
	writeSamples(buf *bytes.Buffer)
}

// Registry stores Prometheus metrics and renders deterministic text exposition output.
type Registry struct {
	mu       sync.RWMutex
	families map[string]metricFamily
}

// NewRegistry returns an empty metrics Registry.
func NewRegistry() *Registry {
	return &Registry{
		families: make(map[string]metricFamily),
	}
}

func (r *Registry) register(f metricFamily) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.families[f.metricName()]; exists {
		panic(fmt.Sprintf("telemetry: duplicate metric registration %q", f.metricName()))
	}
	r.families[f.metricName()] = f
}

// NewCounterVec creates and registers a CounterVec on r.
func (r *Registry) NewCounterVec(name, help string, labelNames ...string) *CounterVec {
	cv := &CounterVec{
		name:       name,
		help:       help,
		labelNames: append([]string(nil), labelNames...),
		series:     make(map[string]*counterSeries),
	}
	r.register(cv)
	return cv
}

// NewGaugeVec creates and registers a GaugeVec on r.
func (r *Registry) NewGaugeVec(name, help string, labelNames ...string) *GaugeVec {
	gv := &GaugeVec{
		name:       name,
		help:       help,
		labelNames: append([]string(nil), labelNames...),
		series:     make(map[string]*gaugeSeries),
	}
	r.register(gv)
	return gv
}

// NewHistogramVec creates and registers a HistogramVec on r.
// If buckets is empty, DefaultBuckets is used.
func (r *Registry) NewHistogramVec(name, help string, buckets []float64, labelNames ...string) *HistogramVec {
	b := normalizeBuckets(buckets)
	hv := &HistogramVec{
		name:       name,
		help:       help,
		labelNames: append([]string(nil), labelNames...),
		buckets:    b,
		series:     make(map[string]*histogramSeries),
	}
	r.register(hv)
	return hv
}

// WriteTo writes all registered metrics in deterministic Prometheus v0.0.4 text format.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.RLock()
	names := make([]string, 0, len(r.families))
	for name := range r.families {
		names = append(names, name)
	}
	sort.Strings(names)
	families := make([]metricFamily, len(names))
	for i, name := range names {
		families[i] = r.families[name]
	}
	r.mu.RUnlock()

	var buf bytes.Buffer
	for _, f := range families {
		buf.WriteString("# HELP ")
		buf.WriteString(f.metricName())
		buf.WriteByte(' ')
		writeEscapedHelp(&buf, f.metricHelp())
		buf.WriteByte('\n')

		buf.WriteString("# TYPE ")
		buf.WriteString(f.metricName())
		buf.WriteByte(' ')
		buf.WriteString(f.metricType())
		buf.WriteByte('\n')

		f.writeSamples(&buf)
	}
	n, err := w.Write(buf.Bytes())
	return int64(n), err
}

// Render returns the full Prometheus v0.0.4 exposition text.
func (r *Registry) Render() string {
	var buf bytes.Buffer
	_, _ = r.WriteTo(&buf)
	return buf.String()
}

// Handler returns an http.Handler serving metrics in Prometheus v0.0.4 text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", PrometheusContentType)
		w.WriteHeader(http.StatusOK)
		_, _ = r.WriteTo(w)
	})
}

// Counter is a monotonically increasing float64 counter.
type Counter struct {
	bits atomic.Uint64
}

// Inc increments the counter by 1.
func (c *Counter) Inc() {
	c.Add(1)
}

// Add adds delta to the counter. Negative deltas are ignored.
func (c *Counter) Add(delta float64) {
	if delta < 0 || math.IsNaN(delta) {
		return
	}
	for {
		old := c.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)
		if c.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Value returns the current counter value.
func (c *Counter) Value() float64 {
	return math.Float64frombits(c.bits.Load())
}

type counterSeries struct {
	labels string
	val    Counter
}

// CounterVec holds a collection of Counters partitioned by label sets.
type CounterVec struct {
	name       string
	help       string
	labelNames []string
	mu         sync.RWMutex
	series     map[string]*counterSeries
}

func (cv *CounterVec) metricName() string { return cv.name }
func (cv *CounterVec) metricHelp() string { return cv.help }
func (cv *CounterVec) metricType() string { return "counter" }

// WithLabelValues returns the Counter for the positional label values matching labelNames.
func (cv *CounterVec) WithLabelValues(values ...string) *Counter {
	key := formatLabelValues(cv.labelNames, values)
	return cv.getOrCreate(key)
}

// With returns the Counter for an arbitrary map of label key-value pairs.
func (cv *CounterVec) With(labels map[string]string) *Counter {
	key := formatLabelMap(labels)
	return cv.getOrCreate(key)
}

// Inc increments the Counter for the given positional label values by 1.
func (cv *CounterVec) Inc(values ...string) {
	cv.WithLabelValues(values...).Inc()
}

// Add adds delta to the Counter for the given positional label values.
func (cv *CounterVec) Add(delta float64, values ...string) {
	cv.WithLabelValues(values...).Add(delta)
}

func (cv *CounterVec) getOrCreate(key string) *Counter {
	cv.mu.RLock()
	s, ok := cv.series[key]
	cv.mu.RUnlock()
	if ok {
		return &s.val
	}
	cv.mu.Lock()
	defer cv.mu.Unlock()
	if s, ok = cv.series[key]; ok {
		return &s.val
	}
	s = &counterSeries{labels: key}
	cv.series[key] = s
	return &s.val
}

func (cv *CounterVec) writeSamples(buf *bytes.Buffer) {
	cv.mu.RLock()
	keys := make([]string, 0, len(cv.series))
	for k := range cv.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := make([]float64, len(keys))
	for i, k := range keys {
		vals[i] = cv.series[k].val.Value()
	}
	cv.mu.RUnlock()

	for i, k := range keys {
		buf.WriteString(cv.name)
		buf.WriteString(k)
		buf.WriteByte(' ')
		writeFloat(buf, vals[i])
		buf.WriteByte('\n')
	}
}

// Gauge is a float64 metric that can go up and down.
type Gauge struct {
	bits atomic.Uint64
}

// Set sets the gauge to v. NaN values are ignored.
func (g *Gauge) Set(v float64) {
	if math.IsNaN(v) {
		return
	}
	g.bits.Store(math.Float64bits(v))
}

// Inc increments the gauge by 1.
func (g *Gauge) Inc() {
	g.Add(1)
}

// Dec decrements the gauge by 1.
func (g *Gauge) Dec() {
	g.Add(-1)
}

// Add adds delta to the gauge. NaN deltas are ignored.
func (g *Gauge) Add(delta float64) {
	if math.IsNaN(delta) {
		return
	}
	for {
		old := g.bits.Load()
		next := math.Float64bits(math.Float64frombits(old) + delta)
		if g.bits.CompareAndSwap(old, next) {
			return
		}
	}
}

// Value returns the current gauge value.
func (g *Gauge) Value() float64 {
	return math.Float64frombits(g.bits.Load())
}

type gaugeSeries struct {
	labels string
	val    Gauge
}

// GaugeVec holds a collection of Gauges partitioned by label sets.
type GaugeVec struct {
	name       string
	help       string
	labelNames []string
	mu         sync.RWMutex
	series     map[string]*gaugeSeries
}

func (gv *GaugeVec) metricName() string { return gv.name }
func (gv *GaugeVec) metricHelp() string { return gv.help }
func (gv *GaugeVec) metricType() string { return "gauge" }

// WithLabelValues returns the Gauge for the positional label values matching labelNames.
func (gv *GaugeVec) WithLabelValues(values ...string) *Gauge {
	key := formatLabelValues(gv.labelNames, values)
	return gv.getOrCreate(key)
}

// With returns the Gauge for an arbitrary map of label key-value pairs.
func (gv *GaugeVec) With(labels map[string]string) *Gauge {
	key := formatLabelMap(labels)
	return gv.getOrCreate(key)
}

// Set sets the Gauge for the given positional label values to v.
func (gv *GaugeVec) Set(v float64, values ...string) {
	gv.WithLabelValues(values...).Set(v)
}

func (gv *GaugeVec) getOrCreate(key string) *Gauge {
	gv.mu.RLock()
	s, ok := gv.series[key]
	gv.mu.RUnlock()
	if ok {
		return &s.val
	}
	gv.mu.Lock()
	defer gv.mu.Unlock()
	if s, ok = gv.series[key]; ok {
		return &s.val
	}
	s = &gaugeSeries{labels: key}
	gv.series[key] = s
	return &s.val
}

func (gv *GaugeVec) writeSamples(buf *bytes.Buffer) {
	gv.mu.RLock()
	keys := make([]string, 0, len(gv.series))
	for k := range gv.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	vals := make([]float64, len(keys))
	for i, k := range keys {
		vals[i] = gv.series[k].val.Value()
	}
	gv.mu.RUnlock()

	for i, k := range keys {
		buf.WriteString(gv.name)
		buf.WriteString(k)
		buf.WriteByte(' ')
		writeFloat(buf, vals[i])
		buf.WriteByte('\n')
	}
}

// Histogram records cumulative bucket counts, sum, and total count of observations.
type Histogram struct {
	mu      sync.Mutex
	buckets []float64
	counts  []uint64
	sum     float64
	count   uint64
}

// Observe records a single observation v. NaN observations are ignored.
func (h *Histogram) Observe(v float64) {
	if math.IsNaN(v) {
		return
	}
	h.mu.Lock()
	h.count++
	h.sum += v
	for i, upper := range h.buckets {
		if v <= upper {
			h.counts[i]++
		}
	}
	h.mu.Unlock()
}

type histogramSeries struct {
	labels string
	raw    string // inner label pairs without braces
	val    Histogram
}

// HistogramVec holds a collection of Histograms partitioned by label sets.
type HistogramVec struct {
	name       string
	help       string
	labelNames []string
	buckets    []float64
	mu         sync.RWMutex
	series     map[string]*histogramSeries
}

func (hv *HistogramVec) metricName() string { return hv.name }
func (hv *HistogramVec) metricHelp() string { return hv.help }
func (hv *HistogramVec) metricType() string { return "histogram" }

// WithLabelValues returns the Histogram for positional label values matching labelNames.
func (hv *HistogramVec) WithLabelValues(values ...string) *Histogram {
	inner := formatLabelValuesInner(hv.labelNames, values)
	return hv.getOrCreate(inner)
}

// With returns the Histogram for an arbitrary map of label key-value pairs.
func (hv *HistogramVec) With(labels map[string]string) *Histogram {
	inner := formatLabelMapInner(labels)
	return hv.getOrCreate(inner)
}

// Observe records v into the Histogram for the given positional label values.
func (hv *HistogramVec) Observe(v float64, values ...string) {
	hv.WithLabelValues(values...).Observe(v)
}

func (hv *HistogramVec) getOrCreate(inner string) *Histogram {
	key := ""
	if inner != "" {
		key = "{" + inner + "}"
	}
	hv.mu.RLock()
	s, ok := hv.series[key]
	hv.mu.RUnlock()
	if ok {
		return &s.val
	}
	hv.mu.Lock()
	defer hv.mu.Unlock()
	if s, ok = hv.series[key]; ok {
		return &s.val
	}
	s = &histogramSeries{
		labels: key,
		raw:    inner,
		val: Histogram{
			buckets: hv.buckets,
			counts:  make([]uint64, len(hv.buckets)),
		},
	}
	hv.series[key] = s
	return &s.val
}

func (hv *HistogramVec) writeSamples(buf *bytes.Buffer) {
	hv.mu.RLock()
	keys := make([]string, 0, len(hv.series))
	for k := range hv.series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	type snap struct {
		labels string
		raw    string
		counts []uint64
		sum    float64
		count  uint64
	}
	snaps := make([]snap, len(keys))
	for i, k := range keys {
		s := hv.series[k]
		s.val.mu.Lock()
		c := make([]uint64, len(s.val.counts))
		copy(c, s.val.counts)
		snaps[i] = snap{
			labels: s.labels,
			raw:    s.raw,
			counts: c,
			sum:    s.val.sum,
			count:  s.val.count,
		}
		s.val.mu.Unlock()
	}
	hv.mu.RUnlock()

	for _, s := range snaps {
		for i, upper := range hv.buckets {
			buf.WriteString(hv.name)
			buf.WriteString("_bucket{")
			if s.raw != "" {
				buf.WriteString(s.raw)
				buf.WriteByte(',')
			}
			buf.WriteString(`le="`)
			writeFloat(buf, upper)
			buf.WriteString(`"} `)
			buf.WriteString(strconv.FormatUint(s.counts[i], 10))
			buf.WriteByte('\n')
		}
		buf.WriteString(hv.name)
		buf.WriteString("_bucket{")
		if s.raw != "" {
			buf.WriteString(s.raw)
			buf.WriteByte(',')
		}
		buf.WriteString(`le="+Inf"} `)
		buf.WriteString(strconv.FormatUint(s.count, 10))
		buf.WriteByte('\n')

		buf.WriteString(hv.name)
		buf.WriteString("_sum")
		buf.WriteString(s.labels)
		buf.WriteByte(' ')
		writeFloat(buf, s.sum)
		buf.WriteByte('\n')

		buf.WriteString(hv.name)
		buf.WriteString("_count")
		buf.WriteString(s.labels)
		buf.WriteByte(' ')
		buf.WriteString(strconv.FormatUint(s.count, 10))
		buf.WriteByte('\n')
	}
}

// ComputeMetrics holds the standard Compute control-plane and node metrics.
type ComputeMetrics struct {
	Registry *Registry

	HTTPRequestsTotal          *CounterVec
	HTTPRequestDurationSeconds *HistogramVec
	SchedulerBindTotal         *CounterVec
	SchedulerQueueDepth        *GaugeVec
	NodeAllocatable            *GaugeVec
	NodeAllocated              *GaugeVec
	ReconcileTotal             *CounterVec
	ReconcileDurationSeconds   *HistogramVec
	NodeLinkConnectedNodes     *GaugeVec
	NodeLinkStreamsActive      *GaugeVec
	StoreTxDurationSeconds     *HistogramVec
	StoreOCCConflictsTotal     *CounterVec
}

// NewComputeMetrics registers and returns the standard Compute control-plane and node metrics.
// If reg is nil, a new Registry is created.
func NewComputeMetrics(reg *Registry) *ComputeMetrics {
	if reg == nil {
		reg = NewRegistry()
	}
	return &ComputeMetrics{
		Registry: reg,
		HTTPRequestsTotal: reg.NewCounterVec(
			"compute_http_requests_total",
			"Total number of HTTP requests processed by the control plane.",
			"method", "route", "status",
		),
		HTTPRequestDurationSeconds: reg.NewHistogramVec(
			"compute_http_request_duration_seconds",
			"Duration of HTTP requests processed by the control plane in seconds.",
			DefaultBuckets,
			"method", "route",
		),
		SchedulerBindTotal: reg.NewCounterVec(
			"compute_scheduler_bind_total",
			"Total number of scheduler bind attempts by result and resource kind.",
			"result", "kind",
		),
		SchedulerQueueDepth: reg.NewGaugeVec(
			"compute_scheduler_queue_depth",
			"Current depth of the scheduler fair queue per tenant.",
			"tenant_id",
		),
		NodeAllocatable: reg.NewGaugeVec(
			"compute_node_allocatable",
			"Allocatable resource capacity reported per node and resource type.",
			"node_id", "resource",
		),
		NodeAllocated: reg.NewGaugeVec(
			"compute_node_allocated",
			"Authoritative allocated resources committed per node and resource type.",
			"node_id", "resource",
		),
		ReconcileTotal: reg.NewCounterVec(
			"compute_reconcile_total",
			"Total number of controller reconcile executions by controller and result.",
			"controller", "result",
		),
		ReconcileDurationSeconds: reg.NewHistogramVec(
			"compute_reconcile_duration_seconds",
			"Duration of controller reconcile executions in seconds.",
			DefaultBuckets,
			"controller",
		),
		NodeLinkConnectedNodes: reg.NewGaugeVec(
			"compute_nodelink_connected_nodes",
			"Number of currently connected nodes by nodelink transport mode.",
			"mode",
		),
		NodeLinkStreamsActive: reg.NewGaugeVec(
			"compute_nodelink_streams_active",
			"Number of active binary nodelink streams by stream type.",
			"stream_type",
		),
		StoreTxDurationSeconds: reg.NewHistogramVec(
			"compute_store_tx_duration_seconds",
			"Duration of store transactions in seconds.",
			DefaultBuckets,
			"op",
		),
		StoreOCCConflictsTotal: reg.NewCounterVec(
			"compute_store_occ_conflicts_total",
			"Total number of store optimistic concurrency control conflicts by resource kind.",
			"kind",
		),
	}
}

func normalizeBuckets(buckets []float64) []float64 {
	if len(buckets) == 0 {
		out := make([]float64, len(DefaultBuckets))
		copy(out, DefaultBuckets)
		return out
	}
	cp := make([]float64, 0, len(buckets))
	for _, b := range buckets {
		if !math.IsNaN(b) && !math.IsInf(b, 1) {
			cp = append(cp, b)
		}
	}
	sort.Float64s(cp)
	out := cp[:0]
	for _, b := range cp {
		if len(out) == 0 || out[len(out)-1] != b {
			out = append(out, b)
		}
	}
	return out
}

func formatLabelValues(names, values []string) string {
	inner := formatLabelValuesInner(names, values)
	if inner == "" {
		return ""
	}
	return "{" + inner + "}"
}

func formatLabelValuesInner(names, values []string) string {
	if len(names) == 0 {
		return ""
	}
	m := make(map[string]string, len(names))
	for i, name := range names {
		var val string
		if i < len(values) {
			val = values[i]
		}
		m[name] = val
	}
	return formatLabelMapInner(m)
}

func formatLabelMap(labels map[string]string) string {
	inner := formatLabelMapInner(labels)
	if inner == "" {
		return ""
	}
	return "{" + inner + "}"
}

func formatLabelMapInner(labels map[string]string) string {
	if len(labels) == 0 {
		return ""
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var buf strings.Builder
	for i, k := range keys {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(k)
		buf.WriteString(`="`)
		writeEscapedLabelValue(&buf, labels[k])
		buf.WriteByte('"')
	}
	return buf.String()
}

func writeEscapedLabelValue(w *strings.Builder, s string) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			w.WriteString(`\\`)
		case '\n':
			w.WriteString(`\n`)
		case '"':
			w.WriteString(`\"`)
		default:
			w.WriteByte(s[i])
		}
	}
}

func writeEscapedHelp(buf *bytes.Buffer, s string) {
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			buf.WriteString(`\\`)
		case '\n':
			buf.WriteString(`\n`)
		default:
			buf.WriteByte(s[i])
		}
	}
}

func writeFloat(buf *bytes.Buffer, v float64) {
	switch {
	case math.IsNaN(v):
		buf.WriteString("NaN")
	case math.IsInf(v, 1):
		buf.WriteString("+Inf")
	case math.IsInf(v, -1):
		buf.WriteString("-Inf")
	default:
		buf.WriteString(strconv.FormatFloat(v, 'g', -1, 64))
	}
}
