package handlers

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func sanitizeNodeToken(t model.NodeToken) model.NodeToken {
	t.TokenHash = ""
	return t
}

// ListNodes handles GET /api/v1/nodes (admin only).
func (d *Deps) ListNodes(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	items, rv, err := store.ListTyped[model.Node](r.Context(), d.Store, model.KindNode, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.NodeList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// GetNode handles GET /api/v1/nodes/{id} (admin only).
func (d *Deps) GetNode(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	var node model.Node
	if err := d.Store.Get(r.Context(), model.KindNode, r.PathValue("id"), &node); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, node)
}

// UpdateNode handles PATCH /api/v1/nodes/{id} (admin only).
func (d *Deps) UpdateNode(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	var req api.UpdateNodeRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	var node model.Node
	if err := d.Store.Get(r.Context(), model.KindNode, id, &node); err != nil {
		WriteError(w, r, err)
		return
	}
	rv := node.ResourceVersion
	if req.ResourceVersion != nil {
		rv = *req.ResourceVersion
	}
	if req.Labels != nil || req.Annotations != nil {
		newRV, err := d.Store.UpdateMeta(r.Context(), model.KindNode, id, rv, func(m *model.ObjectMeta) error {
			if req.Labels != nil {
				m.Labels = req.Labels
			}
			if req.Annotations != nil {
				m.Annotations = req.Annotations
			}
			return nil
		})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		rv = newRV
	}
	if req.Spec != nil {
		if _, err := d.Store.UpdateSpec(r.Context(), model.KindNode, id, rv, func(_ json.RawMessage) (any, error) {
			return *req.Spec, nil
		}); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	var updated model.Node
	if err := d.Store.Get(r.Context(), model.KindNode, id, &updated); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "node.update", model.KindNode, id, "ok", nil)
	WriteJSON(w, http.StatusOK, updated)
}

// DeleteNode handles DELETE /api/v1/nodes/{id} (admin only).
func (d *Deps) DeleteNode(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	var node model.Node
	if err := d.Store.Get(r.Context(), model.KindNode, id, &node); err != nil {
		WriteError(w, r, err)
		return
	}
	if r.URL.Query().Get("force") != "true" {
		sandboxes, _, err := store.ListTyped[model.Sandbox](r.Context(), d.Store, model.KindSandbox, store.ListFilter{})
		if err != nil {
			WriteError(w, r, err)
			return
		}
		for _, sbx := range sandboxes {
			if sbx.Binding != nil && sbx.Binding.NodeID == id {
				WriteJSON(w, http.StatusConflict, api.NewAPIError(
					api.ErrCodeConflict,
					"node still has bound sandboxes; delete or migrate them first (or pass ?force=true)",
					TraceID(r),
				))
				return
			}
		}
	}
	rv, err := d.Store.Delete(r.Context(), model.KindNode, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "node.delete", model.KindNode, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}

// CreateNodeToken handles POST /api/v1/node-tokens (admin only).
func (d *Deps) CreateNodeToken(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	var req api.CreateNodeTokenRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "node-token"
	}
	const maxNodeTokenTTLSeconds = 365 * 24 * 3600
	if req.TTLSeconds < 0 || req.TTLSeconds > maxNodeTokenTTLSeconds {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "ttl_seconds must be between 0 and 31536000", TraceID(r)))
		return
	}
	ttl := 24 * time.Hour
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	}
	plaintext, tokenHash, err := d.Auth.GenerateNodeToken()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	p := d.PrincipalFrom(r)
	tenantID := "tnt_default"
	if p != nil && p.TenantID != "" {
		tenantID = p.TenantID
	}
	tok := model.NodeToken{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewNodeTokenID(),
			Name:     name,
			TenantID: tenantID,
		},
		TokenHash: tokenHash,
		PoolID:    req.PoolID,
		Labels:    req.NodeLabels,
		SingleUse: req.SingleUse,
		ExpiresAt: time.Now().UTC().Add(ttl),
	}
	if err := d.Store.Create(r.Context(), model.KindNodeToken, &tok); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "node_token.create", model.KindNodeToken, tok.ID, "ok", map[string]any{"name": tok.Name})
	WriteJSON(w, http.StatusCreated, api.CreateNodeTokenResponse{
		Token:  sanitizeNodeToken(tok),
		Secret: plaintext,
	})
}

// ListNodeTokens handles GET /api/v1/node-tokens (admin only).
func (d *Deps) ListNodeTokens(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	items, rv, err := store.ListTyped[model.NodeToken](r.Context(), d.Store, model.KindNodeToken, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for i := range items {
		items[i] = sanitizeNodeToken(items[i])
	}
	WriteJSON(w, http.StatusOK, api.NodeTokenList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// DeleteNodeToken handles DELETE /api/v1/node-tokens/{id} (admin only).
func (d *Deps) DeleteNodeToken(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	rv, err := d.Store.Delete(r.Context(), model.KindNodeToken, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "node_token.delete", model.KindNodeToken, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}
