package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/project"
	"github.com/Rashid2G/compute/pkg/api"
)

const projectEnvLeaseTTL = 15 * time.Minute

var (
	projectLeaseManagersMu sync.Mutex
	projectLeaseManagers   = make(map[*Server]*project.LeaseManager)
)

func projectLeaseManagerFor(s *Server) *project.LeaseManager {
	projectLeaseManagersMu.Lock()
	defer projectLeaseManagersMu.Unlock()

	if mgr, ok := projectLeaseManagers[s]; ok && mgr != nil {
		return mgr
	}
	mgr := project.NewLeaseManager()
	projectLeaseManagers[s] = mgr
	return mgr
}

// projectEnvToAPI converts a persisted ProjectEnvironment into its API representation.
func projectEnvToAPI(env *db.ProjectEnvironment) api.ProjectEnvRecord {
	if env == nil {
		return api.ProjectEnvRecord{}
	}
	var lastUsed, created string
	if !env.LastUsedAt.IsZero() {
		lastUsed = env.LastUsedAt.UTC().Format(time.RFC3339)
	}
	if !env.CreatedAt.IsZero() {
		created = env.CreatedAt.UTC().Format(time.RFC3339)
	}
	return api.ProjectEnvRecord{
		ID:          env.ID,
		OwnerID:     env.OwnerID,
		ProjectName: env.ProjectName,
		EnvHash:     env.EnvHash,
		Runtime:     env.Runtime,
		Arch:        env.Arch,
		ArtifactRef: env.ArtifactRef,
		SpecJSON:    env.SpecJSON,
		SizeBytes:   env.SizeBytes,
		Status:      env.Status,
		LastUsedAt:  lastUsed,
		CreatedAt:   created,
	}
}

func (s *Server) resolveProjectEnvArch(ctx context.Context, requested string) string {
	if arch := strings.TrimSpace(requested); arch != "" {
		return arch
	}
	if st := s.getStore(); st != nil {
		if nodes, err := st.ListWorkerNodes(ctx); err == nil {
			for _, n := range nodes {
				if n == nil {
					continue
				}
				if strings.EqualFold(n.Status, "ready") && strings.TrimSpace(n.Arch) != "" {
					return strings.TrimSpace(n.Arch)
				}
			}
		}
	}
	return "amd64"
}

func (s *Server) handleProjectEnvs(w http.ResponseWriter, r *http.Request) {
	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	ownerID, isAdmin, ok := s.callerIdentity(r)
	if !ok {
		httpError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	ctx := r.Context()

	switch r.Method {
	case http.MethodGet:
		listOwner := ownerID
		if isAdmin {
			listOwner = strings.TrimSpace(r.URL.Query().Get("owner_id"))
		}
		envs, err := st.ListProjectEnvironments(ctx, listOwner)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := make([]api.ProjectEnvRecord, 0, len(envs))
		for _, env := range envs {
			out = append(out, projectEnvToAPI(env))
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var req api.ProjectEnvRecord
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		envHash := strings.TrimSpace(req.EnvHash)
		if envHash == "" {
			httpError(w, "env_hash is required", http.StatusBadRequest)
			return
		}
		targetOwner := ownerID
		if isAdmin && strings.TrimSpace(req.OwnerID) != "" {
			targetOwner = strings.TrimSpace(req.OwnerID)
		}
		if id := strings.TrimSpace(req.ID); id != "" && !isAdmin {
			existing, err := st.GetProjectEnvironment(ctx, "", id)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if existing != nil && existing.OwnerID != ownerID {
				httpError(w, "project environment not found", http.StatusNotFound)
				return
			}
		}
		env := &db.ProjectEnvironment{
			ID:          strings.TrimSpace(req.ID),
			OwnerID:     targetOwner,
			ProjectName: strings.TrimSpace(req.ProjectName),
			EnvHash:     envHash,
			Runtime:     strings.TrimSpace(req.Runtime),
			Arch:        strings.TrimSpace(req.Arch),
			ArtifactRef: strings.TrimSpace(req.ArtifactRef),
			SpecJSON:    strings.TrimSpace(req.SpecJSON),
			SizeBytes:   req.SizeBytes,
			Status:      strings.TrimSpace(req.Status),
			LastUsedAt:  time.Now().UTC(),
		}
		if err := st.SaveProjectEnvironment(ctx, env); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(projectEnvToAPI(env))

	default:
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleProjectEnvActions(w http.ResponseWriter, r *http.Request) {
	st := s.getStore()
	if st == nil {
		httpError(w, "store unavailable", http.StatusServiceUnavailable)
		return
	}
	ownerID, isAdmin, ok := s.callerIdentity(r)
	if !ok {
		httpError(w, "authentication required", http.StatusUnauthorized)
		return
	}
	ctx := r.Context()

	path := strings.TrimPrefix(r.URL.Path, "/api/v1/project-envs/")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		httpError(w, "missing project environment id or action", http.StatusBadRequest)
		return
	}

	if len(parts) == 1 {
		switch parts[0] {
		case "resolve":
			if r.Method != http.MethodPost {
				httpError(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleProjectEnvResolve(w, r, st, ownerID)
			return
		case "prune":
			if r.Method != http.MethodPost {
				httpError(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			s.handleProjectEnvPrune(w, r, st, isAdmin)
			return
		}

		id := strings.TrimSpace(parts[0])
		lookupOwner := ownerID
		if isAdmin {
			lookupOwner = ""
		}
		switch r.Method {
		case http.MethodGet:
			env, err := st.GetProjectEnvironment(ctx, lookupOwner, id)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if env == nil {
				httpError(w, "project environment not found", http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(projectEnvToAPI(env))

		case http.MethodDelete:
			env, err := st.GetProjectEnvironment(ctx, lookupOwner, id)
			if err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			if env == nil {
				httpError(w, "project environment not found", http.StatusNotFound)
				return
			}
			if ref := strings.TrimSpace(env.ArtifactRef); ref != "" {
				if backingVM, vmErr := st.GetVM(ctx, ref); vmErr == nil && backingVM != nil {
					if exec, execErr := s.executorForVM(backingVM); execErr == nil {
						_ = exec.DeleteVM(ctx, isAdmin, false, backingVM)
					}
				}
			}
			if err := st.DeleteProjectEnvironment(ctx, lookupOwner, env.ID); err != nil {
				httpError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			s.broadcastClusterUpdate()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status": "deleted",
				"id":     env.ID,
			})

		default:
			httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}

	if len(parts) != 2 {
		httpError(w, "unknown project environment action", http.StatusNotFound)
		return
	}

	id := strings.TrimSpace(parts[0])
	action := strings.TrimSpace(parts[1])
	lookupOwner := ownerID
	if isAdmin {
		lookupOwner = ""
	}
	if r.Method != http.MethodPost {
		httpError(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	env, err := st.GetProjectEnvironment(ctx, lookupOwner, id)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if env == nil {
		httpError(w, "project environment not found", http.StatusNotFound)
		return
	}

	switch action {
	case "release-lease":
		var req api.ProjectEnvReleaseLeaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		projectKey := strings.TrimSpace(req.ProjectKey)
		leaseToken := strings.TrimSpace(req.LeaseToken)
		if projectKey == "" || leaseToken == "" {
			httpError(w, "project_key and lease_token are required", http.StatusBadRequest)
			return
		}
		released := projectLeaseManagerFor(s).Release(env.OwnerID, projectKey, leaseToken)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{
			"released": released,
		})

	case "ready":
		var req api.ProjectEnvReadyRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
			return
		}
		status := strings.TrimSpace(req.Status)
		if status == "" {
			status = "ready"
		}
		env.Status = status
		if ref := strings.TrimSpace(req.ArtifactRef); ref != "" {
			env.ArtifactRef = ref
		}
		if req.SizeBytes > 0 {
			env.SizeBytes = req.SizeBytes
		}
		env.LastUsedAt = time.Now().UTC()
		if err := st.SaveProjectEnvironment(ctx, env); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(projectEnvToAPI(env))

	case "rebuild":
		env.Status = "building"
		env.ArtifactRef = ""
		env.LastUsedAt = time.Now().UTC()
		if err := st.SaveProjectEnvironment(ctx, env); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(projectEnvToAPI(env))

	default:
		httpError(w, "unknown project environment action", http.StatusNotFound)
	}
}

func (s *Server) handleProjectEnvResolve(w http.ResponseWriter, r *http.Request, st *db.Store, ownerID string) {
	var req api.ProjectEnvResolveRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	envHash := strings.TrimSpace(req.EnvHash)
	if envHash == "" {
		httpError(w, "env_hash is required", http.StatusBadRequest)
		return
	}
	ctx := r.Context()
	targetArch := s.resolveProjectEnvArch(ctx, req.Arch)
	projectKey := strings.TrimSpace(req.ProjectKey)
	lifecycle := strings.ToLower(strings.TrimSpace(req.Lifecycle))

	existing, err := st.GetProjectEnvironmentByHash(ctx, ownerID, envHash, targetArch)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := api.ProjectEnvResolveResponse{
		TargetArch: targetArch,
	}

	var env *db.ProjectEnvironment
	if existing != nil && existing.Status == "ready" && !req.Fresh {
		resp.CacheHit = true
		if err := st.TouchProjectEnvironment(ctx, existing.ID); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		existing.LastUsedAt = time.Now().UTC()
		env = existing
	} else {
		projectName := strings.TrimSpace(req.ProjectName)
		runtime := strings.TrimSpace(req.Runtime)
		specJSON := strings.TrimSpace(req.SpecJSON)
		env = &db.ProjectEnvironment{
			OwnerID:     ownerID,
			ProjectName: projectName,
			EnvHash:     envHash,
			Runtime:     runtime,
			Arch:        targetArch,
			SpecJSON:    specJSON,
			ArtifactRef: "",
			SizeBytes:   0,
			Status:      "building",
			LastUsedAt:  time.Now().UTC(),
		}
		if existing != nil {
			env.ID = existing.ID
			env.CreatedAt = existing.CreatedAt
			if env.ProjectName == "" {
				env.ProjectName = existing.ProjectName
			}
			if env.Runtime == "" {
				env.Runtime = existing.Runtime
			}
			if env.SpecJSON == "" {
				env.SpecJSON = existing.SpecJSON
			}
		}
		if err := st.SaveProjectEnvironment(ctx, env); err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.broadcastClusterUpdate()
	}

	if projectKey != "" && lifecycle != "ephemeral" && !req.Fresh {
		warmVM, err := st.FindWarmProjectVM(ctx, ownerID, projectKey, envHash)
		if err != nil {
			httpError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		holder := getActor(r)
		if holder == "" {
			holder = ownerID
		}
		token, acquired := projectLeaseManagerFor(s).TryAcquire(ownerID, projectKey, holder, projectEnvLeaseTTL)
		if warmVM != nil {
			resp.WarmVMID = warmVM.ID
		}
		if acquired {
			resp.LeaseAcquired = true
			resp.LeaseToken = token
		} else {
			resp.EphemeralCloneRequired = true
			resp.LeaseAcquired = false
		}
	}

	resp.Environment = projectEnvToAPI(env)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleProjectEnvPrune(w http.ResponseWriter, r *http.Request, st *db.Store, isAdmin bool) {
	if !isAdmin {
		httpError(w, "admin access required", http.StatusForbidden)
		return
	}
	var req api.ProjectEnvPruneRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		httpError(w, "invalid request payload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.MaxCacheGB < 0 || req.TTLHours < 0 {
		httpError(w, "max_cache_gb and ttl_hours must be non-negative", http.StatusBadRequest)
		return
	}

	var maxBytes int64
	if req.MaxCacheGB > 0 {
		maxBytes = int64(req.MaxCacheGB * 1024 * 1024 * 1024)
	}
	var ttl time.Duration
	if req.TTLHours > 0 {
		ttl = time.Duration(req.TTLHours) * time.Hour
	}

	pruned, err := st.PruneProjectEnvironmentsLRU(r.Context(), maxBytes, ttl)
	if err != nil {
		httpError(w, err.Error(), http.StatusInternalServerError)
		return
	}

	resp := api.ProjectEnvPruneResponse{
		PrunedIDs: make([]string, 0, len(pruned)),
	}
	for _, env := range pruned {
		resp.PrunedCount++
		resp.FreedBytes += env.SizeBytes
		resp.PrunedIDs = append(resp.PrunedIDs, env.ID)
	}
	if len(pruned) > 0 {
		s.broadcastClusterUpdate()
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}
