package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/Rashid2G/compute/internal/tailscale"
	"github.com/Rashid2G/compute/pkg/api"
)

const maxTailscaleToggleBodyBytes = 4096

func (s *Server) getTailscaleManager() *tailscale.Manager {
	s.tailscaleMu.Lock()
	defer s.tailscaleMu.Unlock()
	if s.tailscaleMgr != nil {
		return s.tailscaleMgr
	}
	if testing.Testing() {
		return nil
	}
	s.tailscaleMgr = tailscale.NewManager()
	return s.tailscaleMgr
}

func (s *Server) tailscalePreferredPort() int {
	if s.cfg.Server.TailscaleServePort > 0 && s.cfg.Server.TailscaleServePort <= 65535 {
		return s.cfg.Server.TailscaleServePort
	}
	return tailscale.DefaultServePort
}

func (s *Server) tailscaleStatus(ctx context.Context) api.TailscaleStatusResponse {
	mgr := s.getTailscaleManager()
	if mgr == nil {
		return api.TailscaleStatusResponse{}
	}
	st := mgr.Inspect(ctx, s.cfg.Server.ListenAddr, s.cfg.Server.TLSCertFile != "", s.tailscalePreferredPort())
	return s.tailscaleStatusToAPI(st)
}

func (s *Server) tailscaleStatusToAPI(st tailscale.Status) api.TailscaleStatusResponse {
	resp := api.TailscaleStatusResponse{
		Available:     st.Available,
		Running:       st.Running,
		BackendState:  st.BackendState,
		DNSName:       st.DNSName,
		TailscaleIP:   st.TailscaleIP,
		TailscaleIPs:  st.TailscaleIPs,
		ServeActive:   st.ServeActive,
		ServePort:     st.ServePort,
		ServeURL:      st.ServeURL,
		ServeTarget:   st.ServeTarget,
		ServeConflict: st.ServeConflict,
		Error:         st.Error,
	}
	if err := validateTailscaleServeSecurity(s.cfg); err != nil {
		resp.SecurityBlockReason = err.Error()
	}
	return resp
}

func (s *Server) setTailscaleServe(ctx context.Context, enabled bool, port int) (api.TailscaleStatusResponse, error) {
	s.tailscaleOpMu.Lock()
	defer s.tailscaleOpMu.Unlock()

	if enabled {
		if err := validateTailscaleServeSecurity(s.cfg); err != nil {
			return s.tailscaleStatus(ctx), err
		}
	}

	mgr := s.getTailscaleManager()
	if mgr == nil {
		return api.TailscaleStatusResponse{}, tailscale.ErrNotInstalled
	}

	if port == 0 {
		port = s.tailscalePreferredPort()
	}

	var (
		st  tailscale.Status
		err error
	)
	if enabled {
		st, err = mgr.EnableServe(ctx, s.cfg.Server.ListenAddr, s.cfg.Server.TLSCertFile != "", port)
	} else {
		st, err = mgr.DisableServe(ctx, s.cfg.Server.ListenAddr, s.cfg.Server.TLSCertFile != "", port)
	}
	return s.tailscaleStatusToAPI(st), err
}

// handleTailscaleStatus serves GET /api/v1/nodes/tailscale (admin-only).
func (s *Server) handleTailscaleStatus(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.tailscaleStatus(r.Context()))
}

// handleTailscaleServeToggle serves POST /api/v1/nodes/tailscale/serve (admin-only).
func (s *Server) handleTailscaleServeToggle(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdminAccess(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")

	r.Body = http.MaxBytesReader(w, r.Body, maxTailscaleToggleBodyBytes)
	var req api.TailscaleServeToggleRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			httpError(w, "request entity too large", http.StatusRequestEntityTooLarge)
			return
		}
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return
	}

	if req.Port < 0 || req.Port > 65535 {
		httpError(w, tailscale.ErrInvalidPort.Error(), http.StatusBadRequest)
		return
	}

	if req.Enabled {
		if err := validateTailscaleServeSecurity(s.cfg); err != nil {
			httpError(w, err.Error(), http.StatusBadRequest)
			return
		}
	}

	resp, err := s.setTailscaleServe(r.Context(), req.Enabled, req.Port)
	if err != nil {
		switch {
		case errors.Is(err, tailscale.ErrInvalidPort):
			httpError(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, tailscale.ErrServePortConflict):
			httpError(w, err.Error(), http.StatusConflict)
		case errors.Is(err, tailscale.ErrNotInstalled), errors.Is(err, tailscale.ErrNotRunning):
			httpError(w, err.Error(), http.StatusServiceUnavailable)
		default:
			httpError(w, err.Error(), http.StatusInternalServerError)
		}
		return
	}

	actor := getActor(r)
	eventType := "tailscale.serve.disabled"
	if req.Enabled {
		eventType = "tailscale.serve.enabled"
	}
	s.recordEvent(eventType, actor, "tailscale-serve", "delivered", 10, map[string]interface{}{
		"enabled":    req.Enabled,
		"serve_port": resp.ServePort,
		"serve_url":  resp.ServeURL,
	})

	_ = json.NewEncoder(w).Encode(resp)
}
