package handlers

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/Rashid2G/compute/pkg/model"
)

var restrictedNonAdminPrefixes = func() []netip.Prefix {
	raw := []string{
		"127.0.0.0/8",
		"169.254.0.0/16",
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"100.64.0.0/10",
		"0.0.0.0/8",
	}
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func overlapsRestrictedPrefix(pfx netip.Prefix) bool {
	if pfx.Bits() == 0 {
		return true
	}
	for _, r := range restrictedNonAdminPrefixes {
		if pfx.Overlaps(r) {
			return true
		}
	}
	return false
}

// ListNetworks handles GET /api/v1/networks.
func (d *Deps) ListNetworks(w http.ResponseWriter, r *http.Request) {
	items, rv, err := store.ListTyped[model.Network](r.Context(), d.Store, model.KindNetwork, d.ListFilterFor(r))
	if err != nil {
		WriteError(w, r, err)
		return
	}
	WriteJSON(w, http.StatusOK, api.NetworkList{Items: items, ResourceVersion: rv, Total: len(items)})
}

// CreateNetwork handles POST /api/v1/networks.
func (d *Deps) CreateNetwork(w http.ResponseWriter, r *http.Request) {
	p := d.PrincipalFrom(r)
	var req api.CreateNetworkRequest
	if !DecodeJSON(w, r, &req) {
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "name is required", TraceID(r)))
		return
	}
	if strings.TrimSpace(req.Spec.CIDR) == "" {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.cidr is required", TraceID(r)))
		return
	}
	pfx, err := netip.ParsePrefix(strings.TrimSpace(req.Spec.CIDR))
	if err != nil || !pfx.Addr().Is4() || pfx.Bits() > 30 {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.cidr must be a valid IPv4 CIDR with prefix <= /30", TraceID(r)))
		return
	}
	pfx = pfx.Masked()
	if gw := strings.TrimSpace(req.Spec.Gateway); gw != "" {
		gwAddr, gwErr := netip.ParseAddr(gw)
		if gwErr != nil || !gwAddr.Is4() || !pfx.Contains(gwAddr) {
			WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.gateway must be an IPv4 address within spec.cidr", TraceID(r)))
			return
		}
	}
	if req.Spec.MTU != 0 && (req.Spec.MTU < 576 || req.Spec.MTU > 9000) {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "spec.mtu must be between 576 and 9000", TraceID(r)))
		return
	}
	if req.Spec.Mode == "" {
		req.Spec.Mode = model.NetworkModeIsolated
	}
	switch req.Spec.Mode {
	case model.NetworkModeIsolated, model.NetworkModeShared, model.NetworkModeOverlay:
	default:
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "invalid spec.mode", TraceID(r)))
		return
	}
	if req.Spec.VNI != 0 && !p.IsAdmin() {
		WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to specify explicit VNI", TraceID(r)))
		return
	}
	if !p.IsAdmin() {
		if req.Spec.EgressPolicy.AllowIMDS {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to enable allow_imds", TraceID(r)))
			return
		}
		if req.Spec.EgressPolicy.AllowLAN {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, "admin role required to enable allow_lan", TraceID(r)))
			return
		}
	}
	for _, rawCIDR := range req.Spec.EgressPolicy.AllowedCIDRs {
		rawCIDR = strings.TrimSpace(rawCIDR)
		if rawCIDR == "" {
			continue
		}
		if _, _, parseErr := net.ParseCIDR(rawCIDR); parseErr != nil {
			WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, fmt.Sprintf("invalid allowed_cidr %q", rawCIDR), TraceID(r)))
			return
		}
		allowPfx, pfxErr := netip.ParsePrefix(rawCIDR)
		if pfxErr != nil || !allowPfx.Addr().Is4() {
			WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, fmt.Sprintf("invalid IPv4 allowed_cidr %q", rawCIDR), TraceID(r)))
			return
		}
		if !p.IsAdmin() && overlapsRestrictedPrefix(allowPfx.Masked()) {
			WriteJSON(w, http.StatusForbidden, api.NewAPIError(api.ErrCodePermissionDenied, fmt.Sprintf("admin role required to allow private/link-local/loopback CIDR %q", rawCIDR), TraceID(r)))
			return
		}
	}

	unlock := d.lockTenantQuota(p.TenantID)
	defer unlock()

	// Reject overlapping CIDRs and duplicate VNIs across existing networks.
	existingNets, _, err := store.ListTyped[model.Network](r.Context(), d.Store, model.KindNetwork, store.ListFilter{})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	for i := range existingNets {
		en := &existingNets[i]
		if en.IsDeleting() {
			continue
		}
		if req.Spec.VNI != 0 && en.Spec.VNI == req.Spec.VNI {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, fmt.Sprintf("VNI %d is already in use", req.Spec.VNI), TraceID(r)))
			return
		}
		if epfx, pErr := netip.ParsePrefix(strings.TrimSpace(en.Spec.CIDR)); pErr == nil && epfx.Masked().Overlaps(pfx) {
			WriteJSON(w, http.StatusConflict, api.NewAPIError(api.ErrCodeConflict, fmt.Sprintf("spec.cidr %s overlaps existing network %s", req.Spec.CIDR, en.Spec.CIDR), TraceID(r)))
			return
		}
	}

	if d.Quotas != nil {
		if err := d.Quotas.CheckNetworkQuota(r.Context(), p.TenantID, TraceID(r)); err != nil {
			WriteError(w, r, err)
			return
		}
	}
	netObj := model.Network{
		ObjectMeta: model.ObjectMeta{
			ID:          store.NewNetworkID(),
			Name:        strings.TrimSpace(req.Name),
			TenantID:    p.TenantID,
			Labels:      req.Labels,
			Annotations: req.Annotations,
			Finalizers:  []string{model.FinalizerNetworkCleanup},
		},
		Spec: req.Spec,
		Status: model.NetworkStatus{
			Phase: "Pending",
		},
	}
	if err := d.Store.Create(r.Context(), model.KindNetwork, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	d.RecordAudit(r, "network.create", model.KindNetwork, netObj.ID, "ok", map[string]any{"name": netObj.Name, "cidr": netObj.Spec.CIDR})
	WriteJSON(w, http.StatusCreated, netObj)
}

// GetNetwork handles GET /api/v1/networks/{id}.
func (d *Deps) GetNetwork(w http.ResponseWriter, r *http.Request) {
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, r.PathValue("id"), &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	WriteJSON(w, http.StatusOK, netObj)
}

// DeleteNetwork handles DELETE /api/v1/networks/{id}.
func (d *Deps) DeleteNetwork(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, id, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	deleted, rv, err := d.RequestDelete(r.Context(), model.KindNetwork, id, &netObj.ObjectMeta)
	if err != nil {
		WriteError(w, r, err)
		return
	}
	action := "terminating"
	if deleted {
		action = "delete"
	}
	d.RecordAudit(r, "network.delete", model.KindNetwork, id, "ok", nil)
	WriteJSON(w, http.StatusOK, api.ActionResponse{OK: true, Action: action, ResourceID: id, ResourceVersion: rv})
}

// ListNetworkEndpoints handles GET /api/v1/networks/{id}/endpoints.
func (d *Deps) ListNetworkEndpoints(w http.ResponseWriter, r *http.Request) {
	netID := r.PathValue("id")
	var netObj model.Network
	if err := d.Store.Get(r.Context(), model.KindNetwork, netID, &netObj); err != nil {
		WriteError(w, r, err)
		return
	}
	if !d.RequireTenantAccess(w, r, netObj.TenantID) {
		return
	}
	all, rv, err := store.ListTyped[model.NetworkEndpoint](r.Context(), d.Store, model.KindNetworkEndpoint, store.ListFilter{TenantID: netObj.TenantID})
	if err != nil {
		WriteError(w, r, err)
		return
	}
	filtered := make([]model.NetworkEndpoint, 0)
	for i := range all {
		if all[i].Spec.NetworkID == netID {
			filtered = append(filtered, all[i])
		}
	}
	WriteJSON(w, http.StatusOK, api.NetworkEndpointList{Items: filtered, ResourceVersion: rv, Total: len(filtered)})
}
