package main

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/worker"
	"github.com/Rashid2G/compute/pkg/api"
)

// handleCapabilities serves GET /api/v1/capabilities so CLI, GUI, and SDKs share
// exact cluster-wide runtime availability, unavailability reasons, default images,
// and scheduling policy.
func (s *Server) handleCapabilities(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := s.buildClusterCapabilities(r.Context())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) buildClusterCapabilities(ctx context.Context) api.ClusterCapabilitiesResponse {
	runtimes := map[string]api.RuntimeCapability{
		"firecracker": {
			Kind:               "firecracker",
			Available:          false,
			RequiresKVM:        true,
			SupportsSuspend:    true,
			SupportsDiskExport: true,
			SupportsConsole:    true,
			SupportsBridgeNet:  true,
			ReasonUnavailable:  "no ready compute nodes support firecracker",
		},
		"qemu": {
			Kind:               "qemu",
			Available:          false,
			RequiresKVM:        true,
			SupportsSuspend:    false,
			SupportsDiskExport: true,
			SupportsConsole:    true,
			SupportsBridgeNet:  true,
			ReasonUnavailable:  "no ready compute nodes support qemu",
		},
		"podman": {
			Kind:               "podman",
			Available:          false,
			RequiresKVM:        false,
			SupportsSuspend:    false,
			SupportsDiskExport: true,
			SupportsConsole:    true,
			SupportsBridgeNet:  true,
			ReasonUnavailable:  "no ready compute nodes support podman",
		},
	}

	featureSet := map[string]struct{}{}
	maxProto := 1
	reasons := map[string]string{}

	mergeNodeCaps := func(capsJSON string) {
		if strings.TrimSpace(capsJSON) == "" {
			return
		}
		var raw struct {
			ProtocolVersion int                              `json:"protocol_version"`
			Features        []string                         `json:"features"`
			Runtimes        map[string]api.RuntimeCapability `json:"runtimes"`
			Firecracker     *bool                            `json:"firecracker"`
			Virtualization  *bool                            `json:"virtualization"`
			FCVersion       string                           `json:"firecracker_version"`
		}
		if err := json.Unmarshal([]byte(capsJSON), &raw); err != nil {
			return
		}
		if raw.ProtocolVersion > maxProto {
			maxProto = raw.ProtocolVersion
		}
		for _, f := range raw.Features {
			if f = strings.TrimSpace(f); f != "" {
				featureSet[f] = struct{}{}
			}
		}
		if len(raw.Runtimes) > 0 {
			if maxProto < 2 {
				maxProto = 2
			}
			for k, capVal := range raw.Runtimes {
				key := strings.ToLower(strings.TrimSpace(k))
				if key == "" {
					key = strings.ToLower(strings.TrimSpace(capVal.Kind))
				}
				if key == "" {
					continue
				}
				capVal.Kind = key
				existing, exists := runtimes[key]
				if !exists {
					runtimes[key] = capVal
					if !capVal.Available && capVal.ReasonUnavailable != "" {
						reasons[key] = capVal.ReasonUnavailable
					}
					continue
				}
				if capVal.Available {
					merged := capVal
					merged.ReasonUnavailable = ""
					if merged.Version == "" {
						merged.Version = existing.Version
					}
					if len(existing.Features) > 0 || len(capVal.Features) > 0 {
						merged.Features = make(map[string]bool)
						for fk, fv := range existing.Features {
							if fv {
								merged.Features[fk] = true
							}
						}
						for fk, fv := range capVal.Features {
							if fv {
								merged.Features[fk] = true
							}
						}
					}
					runtimes[key] = merged
				} else if !existing.Available && capVal.ReasonUnavailable != "" && reasons[key] == "" {
					reasons[key] = capVal.ReasonUnavailable
				}
			}
			return
		}
		// Legacy v1 worker fallback.
		fcAvail := true
		if raw.Firecracker != nil {
			fcAvail = *raw.Firecracker
		} else if raw.Virtualization != nil {
			fcAvail = *raw.Virtualization
		}
		if fcAvail {
			fc := runtimes["firecracker"]
			fc.Available = true
			fc.ReasonUnavailable = ""
			if fc.Version == "" {
				fc.Version = raw.FCVersion
			}
			runtimes["firecracker"] = fc
		}
	}

	if st := s.getStore(); st != nil {
		if nodes, err := st.ListWorkerNodes(ctx); err == nil {
			for _, n := range nodes {
				if n == nil || !strings.EqualFold(n.Status, "ready") {
					continue
				}
				mergeNodeCaps(n.CapabilitiesJSON)
			}
		}
	} else if s.hasLocalRuntime() {
		localRuntimes := worker.DetectRuntimes(s.cfg.Server.FirecrackerBin, s.cfg.Server.JailerEnabled)
		raw, _ := json.Marshal(map[string]interface{}{
			"protocol_version": worker.ProtocolVersion,
			"features":         worker.DefaultWorkerFeatures,
			"runtimes":         localRuntimes,
		})
		mergeNodeCaps(string(raw))
	}

	for key, capVal := range runtimes {
		if !capVal.Available {
			if r := reasons[key]; r != "" {
				capVal.ReasonUnavailable = r
				runtimes[key] = capVal
			}
		}
	}

	defaultRuntime := "firecracker"
	for _, candidate := range []string{"firecracker", "qemu", "podman"} {
		if c, ok := runtimes[candidate]; ok && c.Available {
			defaultRuntime = candidate
			break
		}
	}

	features := make([]string, 0, len(featureSet))
	for f := range featureSet {
		features = append(features, f)
	}
	sort.Strings(features)

	policy := api.DefaultSchedulingPolicy()
	if st := s.getStore(); st != nil {
		if p, err := st.GetSchedulingPolicy(ctx); err == nil {
			policy = p
		}
	}

	defaultFCImage := s.cfg.Defaults.Image
	if defaultFCImage == "" {
		defaultFCImage = config.DefaultImageName
	}

	return api.ClusterCapabilitiesResponse{
		DefaultRuntime:  defaultRuntime,
		ProtocolVersion: maxProto,
		Runtimes:        runtimes,
		DefaultImages: map[string]string{
			"firecracker": defaultFCImage,
			"qemu":        "ubuntu-24.04-cloudimg",
			"podman":      config.DefaultPodmanImageName,
		},
		SchedulingPolicy: policy,
		Features:         features,
	}
}
