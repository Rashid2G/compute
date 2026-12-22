package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWorkerUnderlayIPFromRequest(t *testing.T) {
	t.Run("prefers reported non-loopback IP", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", nil)
		r.RemoteAddr = "10.128.0.99:54321"
		caps := map[string]interface{}{"underlay_ip": "10.128.0.22"}
		if got := workerUnderlayIPFromRequest(caps, r); got != "10.128.0.22" {
			t.Fatalf("got %q, want 10.128.0.22", got)
		}
	})

	t.Run("falls back to RemoteAddr when reported IP is empty", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", nil)
		r.RemoteAddr = "10.128.0.42:40123"
		if got := workerUnderlayIPFromRequest(map[string]interface{}{}, r); got != "10.128.0.42" {
			t.Fatalf("got %q, want 10.128.0.42", got)
		}
	})

	t.Run("falls back to RemoteAddr when reported IP is loopback", func(t *testing.T) {
		for _, lo := range []string{"127.0.0.1", "::1", "0.0.0.0"} {
			r := httptest.NewRequest(http.MethodGet, "/api/v1/workers/connect", nil)
			r.RemoteAddr = "10.128.0.77:51234"
			caps := map[string]interface{}{"underlay_ip": lo}
			if got := workerUnderlayIPFromRequest(caps, r); got != "10.128.0.77" {
				t.Fatalf("reported=%q: got %q, want 10.128.0.77", lo, got)
			}
		}
	})

	t.Run("trusts X-Forwarded-For only from loopback proxy", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", nil)
		r.RemoteAddr = "127.0.0.1:45678"
		r.Header.Set("X-Forwarded-For", "10.128.0.55, 127.0.0.1")
		if got := workerUnderlayIPFromRequest(nil, r); got != "10.128.0.55" {
			t.Fatalf("got %q, want 10.128.0.55", got)
		}

		// Direct non-loopback peer cannot spoof X-Forwarded-For.
		r2 := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", nil)
		r2.RemoteAddr = "10.128.0.88:45678"
		r2.Header.Set("X-Forwarded-For", "1.2.3.4")
		if got := workerUnderlayIPFromRequest(nil, r2); got != "10.128.0.88" {
			t.Fatalf("got %q, want 10.128.0.88", got)
		}
	})

	t.Run("defaults to 127.0.0.1 when both missing or loopback", func(t *testing.T) {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/join", nil)
		r.RemoteAddr = "127.0.0.1:12345"
		if got := workerUnderlayIPFromRequest(nil, r); got != "127.0.0.1" {
			t.Fatalf("got %q, want 127.0.0.1", got)
		}
	})
}
