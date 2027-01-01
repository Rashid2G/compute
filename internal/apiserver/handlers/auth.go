package handlers

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

func sanitizeUser(u model.User) model.User {
	u.PasswordHash = ""
	return u
}

func sanitizeAPIKey(k model.APIKey) model.APIKey {
	k.KeyHash = ""
	return k
}

// Login handles POST /api/v1/auth/login.
func (d *Deps) Login(w http.ResponseWriter, r *http.Request) {
	var req api.LoginRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if d.LoginLimiter != nil && !d.LoginLimiter.AllowLogin(r.RemoteAddr, req.Username) {
		WriteJSON(w, http.StatusTooManyRequests, api.NewAPIError(api.ErrCodeRateLimited, "too many login attempts; try again later", TraceID(r)))
		return
	}
	user, err := d.Auth.AuthenticateUser(r.Context(), req.Username, req.Password)
	if err != nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "invalid username or password", TraceID(r)))
		return
	}
	tok, exp, err := d.Auth.IssueToken(user)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if d.Store != nil {
		_ = d.Store.AppendAuditEvent(r.Context(), &model.AuditEvent{
			ID:           store.NewAuditID(),
			TenantID:     user.TenantID,
			ActorID:      user.ID,
			Action:       "auth.login",
			ResourceKind: model.KindUser,
			ResourceID:   user.ID,
			Result:       "ok",
			Details:      map[string]any{"username": user.Username},
			RemoteAddr:   r.RemoteAddr,
			CreatedAt:    time.Now().UTC(),
		})
	}
	WriteJSON(w, http.StatusOK, api.LoginResponse{
		Token:     tok,
		ExpiresAt: exp,
		User:      sanitizeUser(*user),
	})
}

// AuthMe handles GET /api/v1/auth/me.
func (d *Deps) AuthMe(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	var user model.User
	if err := d.Store.Get(r.Context(), model.KindUser, p.UserID, &user); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, sanitizeUser(user))
}

// ListUsers handles GET /api/v1/users (admin only).
func (d *Deps) ListUsers(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	items, rv, err := store.ListTyped[model.User](r.Context(), d.Store, model.KindUser, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for i := range items {
		items[i] = sanitizeUser(items[i])
	}
	WriteJSON(w, http.StatusOK, api.UserList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateUser handles POST /api/v1/users (admin only).
func (d *Deps) CreateUser(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	var req api.CreateUserRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "username and password are required", TraceID(r)))
		return
	}
	if len(req.Password) > 72 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "password must not exceed 72 bytes", TraceID(r)))
		return
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "member"
	}
	switch role {
	case "admin", "member", "viewer":
	default:
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "role must be one of admin, member, viewer", TraceID(r)))
		return
	}
	tenantID := strings.TrimSpace(req.TenantID)
	if tenantID == "" {
		tenantID = "tnt_default"
	}
	var tnt model.Tenant
	if err := d.Store.Get(r.Context(), model.KindTenant, tenantID, &tnt); err != nil {
		WriteError(w, r, err)
		return
	}
	existingUsers, _, err := store.ListTyped[model.User](r.Context(), d.Store, model.KindUser, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	email := strings.TrimSpace(req.Email)
	for i := range existingUsers {
		if strings.EqualFold(existingUsers[i].Username, req.Username) {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "username already exists", TraceID(r)))
			return
		}
		if email != "" && strings.EqualFold(existingUsers[i].Email, email) {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, "email already exists", TraceID(r)))
			return
		}
	}
	hash, err := d.Auth.HashPassword(req.Password)
	if err != nil {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, err.Error(), TraceID(r)))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = req.Username
	}
	user := model.User{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewUserID(),
			Name:     name,
			TenantID: tenantID,
			Labels:   req.Labels,
		},
		Email:        strings.TrimSpace(req.Email),
		Username:     req.Username,
		PasswordHash: hash,
		Role:         role,
	}
	if err := d.Store.Create(r.Context(), model.KindUser, &user); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "user.create", model.KindUser, user.ID, "ok", map[string]any{"username": user.Username, "role": user.Role})
	WriteJSON(w, http.StatusCreated, sanitizeUser(user))
}

// GetUser handles GET /api/v1/users/{id} (admin only).
func (d *Deps) GetUser(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	var user model.User
	if err := d.Store.Get(r.Context(), model.KindUser, r.PathValue("id"), &user); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, user.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, sanitizeUser(user))
}

// DeleteUser handles DELETE /api/v1/users/{id} (admin only).
func (d *Deps) DeleteUser(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	rv, err := d.Store.Delete(r.Context(), model.KindUser, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "user.delete", model.KindUser, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}

// ListAPIKeys handles GET /api/v1/api-keys.
// Non-admins only see their own API keys (horizontal isolation).
func (d *Deps) ListAPIKeys(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	items, rv, err := store.ListTyped[model.APIKey](r.Context(), d.Store, model.KindAPIKey, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	filtered := make([]model.APIKey, 0, len(items))
	for i := range items {
		if !p.IsAdmin() && items[i].UserID != p.UserID {
			continue
		}
		filtered = append(filtered, sanitizeAPIKey(items[i]))
	}
	WriteJSON(w, http.StatusOK, api.APIKeyList{Items: filtered, ResourceVersion: rv, Total: len(filtered)})
}

// CreateAPIKey handles POST /api/v1/api-keys.
func (d *Deps) CreateAPIKey(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	var req api.CreateAPIKeyRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	plaintext, prefix, keyHash, err := d.Auth.GenerateAPIKey()
	if err != nil {
		WriteError(w, r, err)
		return
	}
	const maxAPIKeyTTLSeconds = 10 * 365 * 24 * 3600
	if req.TTLSeconds < 0 || req.TTLSeconds > maxAPIKeyTTLSeconds {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "ttl_seconds must be between 0 and 315360000", TraceID(r)))
		return
	}
	var expiresAt *time.Time
	if req.TTLSeconds > 0 {
		t := time.Now().UTC().Add(time.Duration(req.TTLSeconds) * time.Second)
		expiresAt = &t
	}
	key := model.APIKey{
		ObjectMeta: model.ObjectMeta{
			ID:       store.NewAPIKeyID(),
			Name:     strings.TrimSpace(req.Name),
			TenantID: p.TenantID,
			Labels:   req.Labels,
		},
		UserID:    p.UserID,
		KeyHash:   keyHash,
		Prefix:    prefix,
		Scopes:    req.Scopes,
		ExpiresAt: expiresAt,
	}
	if err := d.Store.Create(r.Context(), model.KindAPIKey, &key); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "api_key.create", model.KindAPIKey, key.ID, "ok", map[string]any{"name": key.Name})
	WriteJSON(w, http.StatusCreated, api.CreateAPIKeyResponse{
		APIKey: sanitizeAPIKey(key),
		Secret: plaintext,
	})
}

// DeleteAPIKey handles DELETE /api/v1/api-keys/{id}.
// Non-admins may only revoke their own API keys.
func (d *Deps) DeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	if p == nil {
		WriteJSON(w, http.StatusUnauthorized, api.NewAPIError(api.ErrCodeUnauthenticated, "authentication required", TraceID(r)))
		return
	}
	id := r.PathValue("id")
	var key model.APIKey
	if err := d.Store.Get(r.Context(), model.KindAPIKey, id, &key); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, key.TenantID) {
		return
	}
	if !p.IsAdmin() && key.UserID != p.UserID {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "cannot delete another user's api key", TraceID(r)))
		return
	}
	rv, err := d.Store.Delete(r.Context(), model.KindAPIKey, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "api_key.delete", model.KindAPIKey, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}

// ListTenants handles GET /api/v1/tenants.
func (d *Deps) ListTenants(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	items, rv, err := store.ListTyped[model.Tenant](r.Context(), d.Store, model.KindTenant, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	if p != nil && !p.IsAdmin() {
		filtered := items[:0]
		for _, t := range items {
			if t.ID == p.TenantID {
				filtered = append(filtered, t)
			}
		}
		items = filtered
	}
	WriteJSON(w, http.StatusOK, api.TenantList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateTenant handles POST /api/v1/tenants (admin only).
func (d *Deps) CreateTenant(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	var req api.CreateTenantRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	id := store.NewTenantID()
	tenant := model.Tenant{
		ObjectMeta: model.ObjectMeta{
			ID:          id,
			Name:        strings.TrimSpace(req.Name),
			TenantID:    id,
			Labels:      req.Labels,
			Annotations: req.Annotations,
		},
		Spec: req.Spec,
	}
	if err := d.Store.Create(r.Context(), model.KindTenant, &tenant); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "tenant.create", model.KindTenant, tenant.ID, "ok", map[string]any{"name": tenant.Name})
	WriteJSON(w, http.StatusCreated, tenant)
}

// GetTenant handles GET /api/v1/tenants/{id}.
func (d *Deps) GetTenant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !d.RequireTenantAccess(w, r, id) {
		return
	}
	var tenant model.Tenant
	if err := d.Store.Get(r.Context(), model.KindTenant, id, &tenant); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, tenant)
}

// UpdateTenant handles PATCH /api/v1/tenants/{id} (admin only).
func (d *Deps) UpdateTenant(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	var req struct {
		Spec            *model.TenantSpec `json:"spec,omitempty"`
		ResourceVersion *int64            `json:"resource_version,omitempty"`
	}
	if !DecodeJSON(w, r, &req) {
		return
	}
	var existing model.Tenant
	if err := d.Store.Get(r.Context(), model.KindTenant, id, &existing); err != nil {
		WriteError(w, r, err)
		return
	}
	expectedRV := existing.ResourceVersion
	if req.ResourceVersion != nil {
		expectedRV = *req.ResourceVersion
	}
	if req.Spec != nil {
		if _, err := d.Store.UpdateSpec(r.Context(), model.KindTenant, id, expectedRV, func(_ json.RawMessage) (any, error) {
			return *req.Spec, nil
		}); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	var updated model.Tenant
	if err := d.Store.Get(r.Context(), model.KindTenant, id, &updated); err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, updated)
}

// DeleteTenant handles DELETE /api/v1/tenants/{id} (admin only).
func (d *Deps) DeleteTenant(w http.ResponseWriter, r *http.Request) {
	if !d.RequireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	rv, err := d.Store.Delete(r.Context(), model.KindTenant, id)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "tenant.delete", model.KindTenant, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: "delete", ResourceID: id, ResourceVersion: rv})
}

// ListAuditEvents handles GET /api/v1/audit.
func (d *Deps) ListAuditEvents(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	tenantID := ""
	if p != nil && !p.IsAdmin() {
		tenantID = p.TenantID
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 1000 {
			limit = n
		}
	}
	events, err := d.Store.ListAuditEvents(r.Context(), tenantID, limit)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	rv, _ := d.Store.LatestResourceVersion(r.Context())
	WriteJSON(w, http.StatusOK, api.AuditEventList{Items: events, ResourceVersion: rv, Total: len(events)})
}
