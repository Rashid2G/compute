package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/coder/websocket"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

// isAdminOnlyWatchKind reports whether kind is restricted strictly to administrators.
func isAdminOnlyWatchKind(k model.ObjectKind) bool {
	switch k {
	case model.KindUser, model.KindNode, model.KindNodeToken, model.KindNodeLease:
		return true
	default:
		return false
	}
}

// sanitizeWatchObject strips secret credential hashes from all serialized watch
// objects before emitting frames on the wire, even for administrators.
func sanitizeWatchObject(kind model.ObjectKind, raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	switch kind {
	case model.KindUser, model.KindAPIKey, model.KindNodeToken:
	default:
		return raw
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return raw
	}
	delete(obj, "password_hash")
	delete(obj, "key_hash")
	delete(obj, "token_hash")
	cleaned, err := json.Marshal(obj)
	if err != nil {
		return raw
	}
	return cleaned
}

// Watch handles GET /api/v1/watch over WebSocket, streaming model.WatchEvent frames
// from store.Watch(ctx, filter, sinceRV). Non-admins are strictly scoped to their tenant
// and blocked from admin-only kinds; credential hashes are always stripped.
func (d *Deps) Watch(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	// Fail closed when principal is absent or a non-admin lacks a tenant scope.
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	if !p.IsAdmin() && p.TenantID == "" {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "tenant scope required", TraceID(r)))
		return
	}

	q := r.URL.Query()
	reqKind := model.ObjectKind(q.Get("kind"))
	if !p.IsAdmin() && reqKind != "" && isAdminOnlyWatchKind(reqKind) {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to watch "+string(reqKind), TraceID(r)))
		return
	}

	filter := store.WatchFilter{
		Kind:     reqKind,
		NodeID:   q.Get("node_id"),
		ObjectID: q.Get("object_id"),
	}
	if !p.IsAdmin() {
		if reqTenant := q.Get("tenant_id"); reqTenant != "" && reqTenant != p.TenantID {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "cross-tenant watch forbidden", TraceID(r)))
			return
		}
		filter.TenantID = p.TenantID
	} else if t := q.Get("tenant_id"); t != "" {
		filter.TenantID = t
	}

	var sinceRV int64
	if raw := q.Get("since_rv"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "invalid since_rv", TraceID(r)))
			return
		}
		sinceRV = parsed
	}

	var acceptOpts *websocket.AcceptOptions
	if patterns := d.wsOriginPatterns(); len(patterns) > 0 {
		acceptOpts = &websocket.AcceptOptions{OriginPatterns: patterns}
	}
	conn, err := websocket.Accept(w, r, acceptOpts)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	// Cancel context when client closes the WebSocket.
	go func() {
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				cancel()
				return
			}
		}
	}()

	ch, err := d.Store.Watch(ctx, filter, sinceRV)
	if err != nil {
		_ = conn.Close(websocket.StatusInternalError, err.Error())
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// Enforce per-event RBAC for wildcard watches by non-admins.
			if !p.IsAdmin() {
				if isAdminOnlyWatchKind(ev.Kind) {
					continue
				}
				if ev.Kind == model.KindAPIKey && len(ev.Object) > 0 {
					var keyMeta struct {
						UserID string `json:"user_id"`
					}
					if err := json.Unmarshal(ev.Object, &keyMeta); err != nil || keyMeta.UserID != p.UserID {
						continue
					}
				}
				if ev.Kind == model.KindTenant && ev.ObjectID != "" && ev.ObjectID != p.TenantID {
					continue
				}
			}

			frame := api.WatchFrame{
				Type:            ev.Type,
				Kind:            ev.Kind,
				ResourceVersion: ev.ResourceVersion,
				Object:          sanitizeWatchObject(ev.Kind, ev.Object),
				ObjectID:        ev.ObjectID,
				TenantID:        ev.TenantID,
				NodeID:          ev.NodeID,
			}
			data, err := json.Marshal(frame)
			if err != nil {
				continue
			}
			writeCtx, writeCancel := context.WithTimeout(ctx, 10*time.Second)
			err = conn.Write(writeCtx, websocket.MessageText, data)
			writeCancel()
			if err != nil {
				return
			}
		}
	}
}
