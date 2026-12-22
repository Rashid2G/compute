package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/master/ipam"
	"github.com/Rashid2G/compute/pkg/api"
)

type networkDetailResponse struct {
	api.NetworkResponse
	Allocations []api.NetworkAllocationResponse `json:"allocations"`
	DNSNames    []string                        `json:"dns_names,omitempty"`
}

func (s *Server) handleNetworks(w http.ResponseWriter, r *http.Request) {
	if s.ipamCtrl == nil {
		httpError(w, "network store unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	ownerID, isAdmin := s.currentOwnerID(r)

	switch r.Method {
	case http.MethodGet:
		listOwner := ownerID
		if isAdmin && r.URL.Query().Get("owner_id") == "" {
			listOwner = ""
		} else if isAdmin && r.URL.Query().Get("owner_id") != "" {
			listOwner = strings.TrimSpace(r.URL.Query().Get("owner_id"))
		}
		nets, err := s.ipamCtrl.ListNetworks(ctx, listOwner)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]api.NetworkResponse, 0, len(nets))
		for _, n := range nets {
			allocs, _ := s.ipamCtrl.ListAllocations(ctx, n.ID)
			out = append(out, networkToAPIResponse(n, len(allocs)))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var req api.NetworkCreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		dnsEnabled := true
		if req.DNSEnabled != nil {
			dnsEnabled = *req.DNSEnabled
		}
		created, err := s.ipamCtrl.CreateNetwork(ctx, ipam.CreateNetworkRequest{
			OwnerID:    ownerID,
			Name:       req.Name,
			CIDR:       req.CIDR,
			EgressMode: req.EgressMode,
			DNSEnabled: dnsEnabled,
		})
		if err != nil {
			switch {
			case errors.Is(err, ipam.ErrCIDROverlap):
				httpError(w, err.Error(), http.StatusConflict)
			case errors.Is(err, ipam.ErrSupernetExhausted), errors.Is(err, ipam.ErrVNIExhausted):
				httpError(w, err.Error(), http.StatusServiceUnavailable)
			case strings.Contains(strings.ToLower(err.Error()), "unique"):
				httpError(w, fmt.Sprintf("network %q already exists", req.Name), http.StatusConflict)
			default:
				httpError(w, err.Error(), http.StatusBadRequest)
			}
			return
		}
		s.recordEvent("network.created", getActor(r), created.Name, "delivered", 15, map[string]interface{}{
			"network_id": created.ID,
			"cidr":       created.CIDR,
			"vni":        created.VNI,
			"egress":     created.EgressMode,
		})
		s.broadcastClusterUpdate()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(networkToAPIResponse(created, 0))

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleNetworkActions(w http.ResponseWriter, r *http.Request) {
	if s.ipamCtrl == nil {
		httpError(w, "network store unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx := r.Context()
	ownerID, isAdmin := s.currentOwnerID(r)
	lookupOwner := ownerID
	if isAdmin {
		lookupOwner = ""
	}

	path := strings.TrimPrefix(r.URL.Path, "/api/v1/networks/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		httpError(w, "missing network id or name", http.StatusBadRequest)
		return
	}
	netRef := parts[0]

	netRec, err := s.ipamCtrl.GetNetwork(ctx, lookupOwner, netRef)
	if err != nil {
		if errors.Is(err, ipam.ErrNetworkNotFound) {
			httpError(w, fmt.Sprintf("network %q not found", netRef), http.StatusNotFound)
			return
		}
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if netRec == nil {
		httpError(w, fmt.Sprintf("network %q not found", netRef), http.StatusNotFound)
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			allocs, err := s.buildNetworkAllocationResponses(ctx, netRec)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			dnsNames := make([]string, 0, len(allocs))
			for _, a := range allocs {
				if a.VMName != "" && netRec.DNSEnabled {
					dnsNames = append(dnsNames, fmt.Sprintf("%s.%s.internal", a.VMName, netRec.Name))
				}
			}
			sort.Strings(dnsNames)
			resp := networkDetailResponse{
				NetworkResponse: networkToAPIResponse(netRec, len(allocs)),
				Allocations:     allocs,
				DNSNames:        dnsNames,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)

		case http.MethodDelete:
			force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("force") == "1"
			if err := s.ipamCtrl.DeleteNetwork(ctx, lookupOwner, netRec.ID, force); err != nil {
				if errors.Is(err, ipam.ErrNetworkInUse) {
					httpError(w, err.Error(), http.StatusConflict)
					return
				}
				if errors.Is(err, ipam.ErrNetworkNotFound) {
					httpError(w, err.Error(), http.StatusNotFound)
					return
				}
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil {
				_ = s.vmMgr.GetNetworkManager().RemoveManagedNetwork(ctx, uint32(netRec.VNI), netRec.ID)
			}
			s.recordEvent("network.deleted", getActor(r), netRec.Name, "delivered", 15, map[string]interface{}{
				"network_id": netRec.ID,
			})
			s.broadcastClusterUpdate()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "deleted", "id": netRec.ID, "name": netRec.Name})

		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	switch parts[1] {
	case "allocations":
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		allocs, err := s.buildNetworkAllocationResponses(ctx, netRec)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(allocs)

	case "dns":
		if r.Method != http.MethodGet {
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		netName, records, err := s.ipamCtrl.BuildDNSRecords(ctx, netRec.ID)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"network_id":   netRec.ID,
			"network_name": netName,
			"gateway_ip":   netRec.GatewayIP,
			"dns_enabled":  netRec.DNSEnabled,
			"records":      records,
		})

	default:
		httpError(w, "unknown network action", http.StatusNotFound)
	}
}

func (s *Server) buildNetworkAllocationResponses(ctx context.Context, netRec *db.Network) ([]api.NetworkAllocationResponse, error) {
	allocs, err := s.ipamCtrl.ListAllocations(ctx, netRec.ID)
	if err != nil {
		return nil, err
	}
	vmsByID := map[string]*db.VM{}
	if st := s.getStore(); st != nil {
		if vms, err := st.ListNetworkVMs(ctx, netRec.ID); err == nil {
			for _, v := range vms {
				if v != nil {
					if v.InternalID != "" {
						vmsByID[v.InternalID] = v
					}
					if v.ID != "" {
						vmsByID[v.ID] = v
					}
				}
			}
		}
	}
	out := make([]api.NetworkAllocationResponse, 0, len(allocs))
	for _, a := range allocs {
		item := api.NetworkAllocationResponse{
			ID:        a.ID,
			NetworkID: a.NetworkID,
			IP:        a.IP,
			VMID:      a.VMID,
			MAC:       a.MAC,
			NodeID:    a.NodeID,
			CreatedAt: a.CreatedAt.UTC().Unix(),
		}
		if v := vmsByID[a.VMID]; v != nil {
			item.VMName = v.Name
			item.Runtime = v.Runtime
			if item.Runtime == "" {
				item.Runtime = "firecracker"
			}
		}
		out = append(out, item)
	}
	return out, nil
}

func (s *Server) syncNetworkDNSToWorkers(ctx context.Context, networkID string) {
	if s.ipamCtrl == nil || strings.TrimSpace(networkID) == "" {
		return
	}
	netRec, err := s.ipamCtrl.GetNetwork(ctx, "", networkID)
	if err != nil || netRec == nil || !netRec.DNSEnabled {
		return
	}
	netName, records, err := s.ipamCtrl.BuildDNSRecords(ctx, netRec.ID)
	if err != nil {
		return
	}
	if s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil {
		s.vmMgr.GetNetworkManager().SyncManagedNetworkDNS(netRec.ID, netName, netRec.GatewayIP, netRec.EgressMode == "none", records)
	}
	if s.workers == nil {
		return
	}
	msg := api.WorkerNetworkDNSSync{
		WorkerMessage: api.WorkerMessage{
			Version: 2,
			Type:    "network.dns.sync",
			ID:      "dns-" + netRec.ID,
		},
		NetworkID:   netRec.ID,
		NetworkName: netName,
		GatewayIP:   netRec.GatewayIP,
		EgressMode:  netRec.EgressMode,
		Records:     records,
	}
	for _, w := range s.workers.List() {
		if w == nil || w.ID == "" {
			continue
		}
		_ = s.workers.Send(ctx, w.ID, msg)
	}
}

func networkToAPIResponse(n *db.Network, allocCount int) api.NetworkResponse {
	return api.NetworkResponse{
		ID:               n.ID,
		OwnerID:          n.OwnerID,
		Name:             n.Name,
		CIDR:             n.CIDR,
		GatewayIP:        n.GatewayIP,
		VNI:              n.VNI,
		EgressMode:       n.EgressMode,
		DNSEnabled:       n.DNSEnabled,
		AllocationsCount: allocCount,
		CreatedAt:        n.CreatedAt.UTC().Unix(),
		UpdatedAt:        n.UpdatedAt.UTC().Unix(),
	}
}
