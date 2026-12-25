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

// Watch handles GET /api/v1/watch over WebSocket, streaming model.WatchEvent frames
// from store.Watch(ctx, filter, sinceRV). Non-admins are strictly scoped to their tenant.
func (d *Deps) Watch(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	q := r.URL.Query()

	filter := store.WatchFilter{
		Kind:     model.ObjectKind(q.Get("kind")),
		NodeID:   q.Get("node_id"),
		ObjectID: q.Get("object_id"),
	}
	if p != nil && !p.IsAdmin() {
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

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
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
			frame := api.WatchFrame{
				Type:            ev.Type,
				Kind:            ev.Kind,
				ResourceVersion: ev.ResourceVersion,
				Object:          ev.Object,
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
