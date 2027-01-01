package telemetry

import (
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
)

// LogConfig configures structured logging for Compute control-plane and node binaries.
type LogConfig struct {
	// Format selects "json" (default) or "text".
	Format string
	// Level selects "debug", "info" (default), "warn", or "error".
	Level string
	// Writer sets the log output destination (defaults to os.Stderr).
	Writer io.Writer
	// AddSource includes source file and line info when true.
	AddSource bool
}

// Correlation carries request and resource identifiers attached to logs and traces.
type Correlation struct {
	RequestID  string
	TenantID   string
	ResourceID string
	Generation int64
	NodeID     string
}

type correlationKey struct{}

// NewLogger constructs a structured log/slog Logger from cfg.
func NewLogger(cfg LogConfig) *slog.Logger {
	w := cfg.Writer
	if w == nil {
		w = os.Stderr
	}
	opts := &slog.HandlerOptions{
		Level:     parseLogLevel(cfg.Level),
		AddSource: cfg.AddSource,
	}

	var handler slog.Handler
	switch strings.ToLower(strings.TrimSpace(cfg.Format)) {
	case "text":
		handler = slog.NewTextHandler(w, opts)
	default:
		handler = slog.NewJSONHandler(w, opts)
	}
	return slog.New(handler)
}

func parseLogLevel(raw string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// WithCorrelation returns a derived context carrying c merged with any existing correlation.
// Non-empty string fields and non-zero Generation override existing values.
func WithCorrelation(ctx context.Context, c Correlation) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	merged := CorrelationFromContext(ctx)
	if c.RequestID != "" {
		merged.RequestID = c.RequestID
	}
	if c.TenantID != "" {
		merged.TenantID = c.TenantID
	}
	if c.ResourceID != "" {
		merged.ResourceID = c.ResourceID
	}
	if c.Generation != 0 {
		merged.Generation = c.Generation
	}
	if c.NodeID != "" {
		merged.NodeID = c.NodeID
	}
	return context.WithValue(ctx, correlationKey{}, merged)
}

// CorrelationFromContext returns the Correlation stored on ctx, or a zero Correlation if absent.
func CorrelationFromContext(ctx context.Context) Correlation {
	if ctx == nil {
		return Correlation{}
	}
	c, _ := ctx.Value(correlationKey{}).(Correlation)
	return c
}

// LoggerFromContext returns fallback enriched with any non-empty correlation fields on ctx.
// If fallback is nil, slog.Default() is used.
func LoggerFromContext(ctx context.Context, fallback *slog.Logger) *slog.Logger {
	base := fallback
	if base == nil {
		base = slog.Default()
	}
	c := CorrelationFromContext(ctx)
	var attrs []any
	if c.RequestID != "" {
		attrs = append(attrs, slog.String("request_id", c.RequestID))
	}
	if c.TenantID != "" {
		attrs = append(attrs, slog.String("tenant_id", c.TenantID))
	}
	if c.ResourceID != "" {
		attrs = append(attrs, slog.String("resource_id", c.ResourceID))
	}
	if c.Generation != 0 {
		attrs = append(attrs, slog.Int64("generation", c.Generation))
	}
	if c.NodeID != "" {
		attrs = append(attrs, slog.String("node_id", c.NodeID))
	}
	if len(attrs) == 0 {
		return base
	}
	return base.With(attrs...)
}
