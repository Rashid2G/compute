package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/cni"
	"github.com/Rashid2G/compute/internal/cri"
	"github.com/Rashid2G/compute/internal/cri/podman"
	"github.com/Rashid2G/compute/internal/csi"
	"github.com/Rashid2G/compute/internal/store"
	"github.com/Rashid2G/compute/pkg/model"
)

const (
	annotationSuspendMode = "compute.io/suspend-mode"
	suspendModeHibernate  = "hibernate"

	condArtifactReady = "ArtifactReady"
	condStorageReady  = "StorageReady"
	condNetworkReady  = "NetworkReady"
	condRuntimeReady  = "RuntimeReady"

	defaultStopTimeout = 10 * time.Second
)

func (a *Agent) reconcileKey(ctx context.Context, key reconcileKey) error {
	switch key.kind {
	case keySandbox:
		return a.reconcileSandbox(ctx, key.id)
	case keyNetwork:
		return a.reconcileNetwork(ctx)
	case keyVolume:
		return a.reconcileVolume(ctx, key.id)
	case keyVolumeSnapshot:
		return a.reconcileVolumeSnapshot(ctx, key.id)
	case keyArtifact:
		return a.reconcileArtifact(ctx, key.id)
	default:
		return nil
	}
}

func (a *Agent) reconcileSandbox(ctx context.Context, sandboxID string) error {
	a.cacheMu.RLock()
	sbx, ok := a.sandboxes[sandboxID]
	a.cacheMu.RUnlock()
	if !ok || sbx.Binding == nil || sbx.Binding.NodeID != a.Config.NodeID {
		// Sandbox was deleted or migrated away from this node; clean up any
		// leftover local runtime/CNI resources without mutating the control plane.
		return a.cleanupLocalSandbox(ctx, sandboxID)
	}

	rt, hasRT := a.CRI.Get(sbx.Spec.Runtime)

	// 1. Deletion path: tear down runtime, release artifact refs, clean CNI, remove finalizer.
	if sbx.IsDeleting() {
		if hasRT {
			if err := rt.Stop(ctx, sbx.ID, defaultStopTimeout); err != nil && !errors.Is(err, cri.ErrNotFound) {
				return fmt.Errorf("stop deleting sandbox %s: %w", sbx.ID, err)
			}
			if err := rt.Delete(ctx, sbx.ID); err != nil && !errors.Is(err, cri.ErrNotFound) {
				return fmt.Errorf("delete sandbox %s: %w", sbx.ID, err)
			}
		}
		a.releaseSandboxArtifact(sbx.ID)
		if a.CNI != nil {
			if err := a.reconcileNetwork(ctx); err != nil {
				return fmt.Errorf("clean CNI for deleting sandbox %s: %w", sbx.ID, err)
			}
		}
		if sbx.HasFinalizer(model.FinalizerSandboxCleanup) {
			newRV, err := a.client.RemoveFinalizer(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, model.FinalizerSandboxCleanup)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				return fmt.Errorf("remove sandbox finalizer %s: %w", sbx.ID, err)
			}
			a.cacheMu.Lock()
			if cur, exists := a.sandboxes[sbx.ID]; exists && cur.ResourceVersion == sbx.ResourceVersion {
				cur.ResourceVersion = newRV
				cur.RemoveFinalizer(model.FinalizerSandboxCleanup)
				a.sandboxes[sbx.ID] = cur
			}
			a.cacheMu.Unlock()
		}
		return nil
	}

	// Non-deleting path requires the requested runtime driver to be registered.
	if !hasRT {
		status := sbx.Status
		status.Phase = "Failed"
		status.ObservedGeneration = sbx.Generation
		status.Reason = "RuntimeUnavailable"
		status.Message = fmt.Sprintf("runtime %q not available on node %s", sbx.Spec.Runtime, a.Config.NodeID)
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               condRuntimeReady,
			Status:             model.ConditionFalse,
			Reason:             "RuntimeUnavailable",
			Message:            status.Message,
			ObservedGeneration: sbx.Generation,
		})
		return a.reportSandboxStatus(ctx, sbx, status)
	}

	switch sbx.Spec.DesiredState {
	case model.DesiredStateRunning, "":
		return a.convergeSandboxRunning(ctx, sbx, rt)
	case model.DesiredStateStopped:
		return a.convergeSandboxStopped(ctx, sbx, rt)
	case model.DesiredStateSuspended:
		return a.convergeSandboxSuspended(ctx, sbx, rt)
	default:
		return nil
	}
}

func (a *Agent) convergeSandboxRunning(ctx context.Context, sbx model.Sandbox, rt cri.Runtime) error {
	status := sbx.Status
	gen := sbx.Generation

	// Step A: Ensure artifact cached (ArtifactReady).
	rootfsPath, artErr := a.ensureSandboxArtifact(ctx, sbx)
	if artErr != nil {
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               condArtifactReady,
			Status:             model.ConditionFalse,
			Reason:             "ArtifactPullFailed",
			Message:            artErr.Error(),
			ObservedGeneration: gen,
		})
		status.Reason = "ArtifactPullFailed"
		status.Message = artErr.Error()
		_ = a.reportSandboxStatus(ctx, sbx, status)
		return artErr
	}
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condArtifactReady,
		Status:             model.ConditionTrue,
		Reason:             "Cached",
		ObservedGeneration: gen,
	})

	// Step B: Ensure volumes created & mounted (StorageReady).
	mounts, volErr := a.ensureSandboxVolumes(ctx, sbx)
	if volErr != nil {
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               condStorageReady,
			Status:             model.ConditionFalse,
			Reason:             "VolumeProvisionFailed",
			Message:            volErr.Error(),
			ObservedGeneration: gen,
		})
		status.Reason = "VolumeProvisionFailed"
		status.Message = volErr.Error()
		_ = a.reportSandboxStatus(ctx, sbx, status)
		return volErr
	}
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condStorageReady,
		Status:             model.ConditionTrue,
		Reason:             "Provisioned",
		ObservedGeneration: gen,
	})

	// Step C: Reconcile CNI networking (NetworkReady).
	if a.CNI != nil {
		if netErr := a.reconcileNetwork(ctx); netErr != nil {
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               condNetworkReady,
				Status:             model.ConditionFalse,
				Reason:             "CNIReconcileFailed",
				Message:            netErr.Error(),
				ObservedGeneration: gen,
			})
			status.Reason = "CNIReconcileFailed"
			status.Message = netErr.Error()
			_ = a.reportSandboxStatus(ctx, sbx, status)
			return netErr
		}
	}
	netAttach, endpoints, hasEP := a.buildSandboxNetworkAttachment(sbx.ID)
	if len(sbx.Spec.Networks) > 0 && !hasEP {
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               condNetworkReady,
			Status:             model.ConditionFalse,
			Reason:             "WaitingForEndpoint",
			Message:            "waiting for network endpoint allocation",
			ObservedGeneration: gen,
		})
		status.Reason = "WaitingForEndpoint"
		status.Message = "waiting for network endpoint allocation"
		_ = a.reportSandboxStatus(ctx, sbx, status)
		return fmt.Errorf("waiting for network endpoint allocation for sandbox %s", sbx.ID)
	}
	status.Endpoints = endpoints
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condNetworkReady,
		Status:             model.ConditionTrue,
		Reason:             "Configured",
		ObservedGeneration: gen,
	})

	// Step D: Converge CRI runtime (RuntimeReady).
	cfg := a.buildSandboxConfig(sbx, rootfsPath, mounts, netAttach)
	rtStatus, err := rt.Status(ctx, sbx.ID)
	if errors.Is(err, cri.ErrNotFound) {
		if _, createErr := rt.Create(ctx, cfg); createErr != nil && !errors.Is(createErr, cri.ErrAlreadyExists) {
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               condRuntimeReady,
				Status:             model.ConditionFalse,
				Reason:             "CreateFailed",
				Message:            createErr.Error(),
				ObservedGeneration: gen,
			})
			status.Reason = "CreateFailed"
			status.Message = createErr.Error()
			_ = a.reportSandboxStatus(ctx, sbx, status)
			return fmt.Errorf("cri create %s: %w", sbx.ID, createErr)
		}
		if startErr := rt.Start(ctx, sbx.ID); startErr != nil {
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               condRuntimeReady,
				Status:             model.ConditionFalse,
				Reason:             "StartFailed",
				Message:            startErr.Error(),
				ObservedGeneration: gen,
			})
			status.Reason = "StartFailed"
			status.Message = startErr.Error()
			_ = a.reportSandboxStatus(ctx, sbx, status)
			return fmt.Errorf("cri start %s: %w", sbx.ID, startErr)
		}
	} else if err != nil {
		return fmt.Errorf("cri status %s: %w", sbx.ID, err)
	} else {
		switch rtStatus.State {
		case cri.StateRunning:
			// Already running.
		case cri.StatePaused:
			if err := rt.Resume(ctx, sbx.ID); err != nil {
				return fmt.Errorf("cri resume %s: %w", sbx.ID, err)
			}
		case cri.StateHibernated:
			snapDir := filepath.Join(a.Config.StateDir, "sandboxes", sbx.ID, "snapshot")
			if _, err := rt.Restore(ctx, cfg, snapDir); err != nil {
				return fmt.Errorf("cri restore %s: %w", sbx.ID, err)
			}
		default:
			if err := rt.Start(ctx, sbx.ID); err != nil {
				return fmt.Errorf("cri start %s: %w", sbx.ID, err)
			}
		}
	}

	// For Podman sandboxes, container netns PID only exists after CRI Start;
	// attach veth + nftables + WireGuard + bridge DNS immediately now.
	if sbx.Spec.Runtime == model.RuntimePodman && a.CNI != nil {
		if netErr := a.reconcileNetwork(ctx); netErr != nil {
			model.SetCondition(&status.Conditions, model.Condition{
				Type:               condNetworkReady,
				Status:             model.ConditionFalse,
				Reason:             "CNIAttachFailed",
				Message:            netErr.Error(),
				ObservedGeneration: gen,
			})
			status.Reason = "CNIAttachFailed"
			status.Message = netErr.Error()
			_ = a.reportSandboxStatus(ctx, sbx, status)
			return netErr
		}
		_, status.Endpoints, _ = a.buildSandboxNetworkAttachment(sbx.ID)
		model.SetCondition(&status.Conditions, model.Condition{
			Type:               condNetworkReady,
			Status:             model.ConditionTrue,
			Reason:             "Configured",
			ObservedGeneration: gen,
		})
	}

	// Execute startup_script once per sandbox across all runtimes (Firecracker, QEMU, Podman).
	if strings.TrimSpace(sbx.Spec.StartupScript) != "" {
		a.runStartupScriptOnce(ctx, sbx, rt)
	}

	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condRuntimeReady,
		Status:             model.ConditionTrue,
		Reason:             "Running",
		ObservedGeneration: gen,
	})
	status.Phase = "Running"
	status.ObservedGeneration = gen
	status.Reason = ""
	status.Message = ""
	if status.StartedAt == nil {
		now := time.Now().UTC()
		status.StartedAt = &now
	}
	status.StoppedAt = nil

	return a.reportSandboxStatus(ctx, sbx, status)
}

func (a *Agent) cleanupLocalSandbox(ctx context.Context, sandboxID string) error {
	cleaned := false
	runtimes := a.CRI.List()
	if handle, err := cri.LoadHandle(a.Config.StateDir, sandboxID); err == nil && handle.Runtime != "" {
		if rt, ok := a.CRI.Get(handle.Runtime); ok {
			runtimes = []cri.Runtime{rt}
		} else {
			runtimes = nil
		}
	}
	for _, rt := range runtimes {
		if _, err := rt.Status(ctx, sandboxID); err == nil {
			if stopErr := rt.Stop(ctx, sandboxID, defaultStopTimeout); stopErr != nil && !errors.Is(stopErr, cri.ErrNotFound) {
				return fmt.Errorf("stop migrated/removed sandbox %s: %w", sandboxID, stopErr)
			}
			if delErr := rt.Delete(ctx, sandboxID); delErr != nil && !errors.Is(delErr, cri.ErrNotFound) {
				return fmt.Errorf("delete migrated/removed sandbox %s: %w", sandboxID, delErr)
			}
			cleaned = true
		}
	}
	a.releaseSandboxArtifact(sandboxID)
	a.localMu.Lock()
	delete(a.startupScriptDone, sandboxID)
	a.localMu.Unlock()
	if cleaned && a.CNI != nil {
		if err := a.reconcileNetwork(ctx); err != nil {
			return fmt.Errorf("clean CNI for migrated/removed sandbox %s: %w", sandboxID, err)
		}
	}
	return nil
}

func (a *Agent) runStartupScriptOnce(ctx context.Context, sbx model.Sandbox, rt cri.Runtime) {
	a.localMu.Lock()
	if _, done := a.startupScriptDone[sbx.ID]; done {
		a.localMu.Unlock()
		return
	}
	a.localMu.Unlock()

	var markerPath string
	if strings.TrimSpace(a.Config.StateDir) != "" {
		if sbDir, err := cri.SandboxDir(a.Config.StateDir, sbx.ID); err == nil {
			markerPath = filepath.Join(sbDir, "startup_script.done")
			if _, statErr := os.Stat(markerPath); statErr == nil {
				a.localMu.Lock()
				a.startupScriptDone[sbx.ID] = struct{}{}
				a.localMu.Unlock()
				return
			}
		}
	}

	res, err := rt.Exec(ctx, sbx.ID, cri.ExecSpec{
		Cmd:     []string{"/bin/sh", "-c", sbx.Spec.StartupScript},
		Timeout: 60 * time.Second,
	})
	if err != nil {
		a.Logger.Warn("nodeagent startup_script failed",
			"sandbox_id", sbx.ID,
			"error", err.Error(),
		)
	} else if res != nil && res.ExitCode != 0 {
		a.Logger.Warn("nodeagent startup_script exited non-zero",
			"sandbox_id", sbx.ID,
			"exit_code", res.ExitCode,
			"stderr", strings.TrimSpace(string(res.Stderr)),
		)
	}

	a.localMu.Lock()
	a.startupScriptDone[sbx.ID] = struct{}{}
	a.localMu.Unlock()
	if markerPath != "" {
		_ = os.MkdirAll(filepath.Dir(markerPath), 0o750)
		_ = os.WriteFile(markerPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600)
	}
}

func (a *Agent) convergeSandboxStopped(ctx context.Context, sbx model.Sandbox, rt cri.Runtime) error {
	status := sbx.Status
	gen := sbx.Generation

	rtStatus, err := rt.Status(ctx, sbx.ID)
	if err == nil && rtStatus.State != cri.StateStopped {
		if stopErr := rt.Stop(ctx, sbx.ID, defaultStopTimeout); stopErr != nil && !errors.Is(stopErr, cri.ErrNotFound) {
			return fmt.Errorf("cri stop %s: %w", sbx.ID, stopErr)
		}
	} else if err != nil && !errors.Is(err, cri.ErrNotFound) {
		return fmt.Errorf("cri status %s: %w", sbx.ID, err)
	}

	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condRuntimeReady,
		Status:             model.ConditionFalse,
		Reason:             "Stopped",
		ObservedGeneration: gen,
	})
	status.Phase = "Stopped"
	status.ObservedGeneration = gen
	status.Reason = ""
	status.Message = ""
	if status.StoppedAt == nil {
		now := time.Now().UTC()
		status.StoppedAt = &now
	}
	return a.reportSandboxStatus(ctx, sbx, status)
}

func (a *Agent) convergeSandboxSuspended(ctx context.Context, sbx model.Sandbox, rt cri.Runtime) error {
	status := sbx.Status
	gen := sbx.Generation

	hibernate := strings.EqualFold(strings.TrimSpace(sbx.Annotations[annotationSuspendMode]), suspendModeHibernate)

	rtStatus, err := rt.Status(ctx, sbx.ID)
	if err != nil && !errors.Is(err, cri.ErrNotFound) {
		return fmt.Errorf("cri status %s: %w", sbx.ID, err)
	}

	if err == nil {
		if hibernate {
			if rtStatus.State != cri.StateHibernated {
				snapDir := filepath.Join(a.Config.StateDir, "sandboxes", sbx.ID, "snapshot")
				if hErr := rt.Hibernate(ctx, sbx.ID, snapDir); hErr != nil {
					return fmt.Errorf("cri hibernate %s: %w", sbx.ID, hErr)
				}
			}
		} else {
			if rtStatus.State != cri.StatePaused {
				if pErr := rt.Pause(ctx, sbx.ID); pErr != nil {
					return fmt.Errorf("cri pause %s: %w", sbx.ID, pErr)
				}
			}
		}
	}

	reason := "Paused"
	if hibernate {
		reason = "Hibernated"
	}
	model.SetCondition(&status.Conditions, model.Condition{
		Type:               condRuntimeReady,
		Status:             model.ConditionFalse,
		Reason:             reason,
		ObservedGeneration: gen,
	})
	status.Phase = "Suspended"
	status.ObservedGeneration = gen
	status.Reason = ""
	status.Message = ""
	return a.reportSandboxStatus(ctx, sbx, status)
}

func (a *Agent) ensureSandboxArtifact(ctx context.Context, sbx model.Sandbox) (string, error) {
	if a.Artifacts == nil || strings.TrimSpace(sbx.Spec.ImageRef) == "" {
		return "", nil
	}

	ref := strings.TrimSpace(sbx.Spec.ImageRef)
	a.cacheMu.RLock()
	var matched *model.Artifact
	if art, ok := a.artifacts[ref]; ok {
		cp := art
		matched = &cp
	} else {
		for _, art := range a.artifacts {
			if art.Name == ref || art.Spec.Digest == ref {
				cp := art
				matched = &cp
				break
			}
		}
	}
	a.cacheMu.RUnlock()

	if matched == nil {
		return "", nil
	}

	path, err := a.Artifacts.Ensure(ctx, *matched, a.chunkFetcher())
	if err != nil {
		return "", err
	}
	a.acquireSandboxArtifact(sbx.ID, matched.Spec.Digest)
	return path, nil
}

func (a *Agent) ensureSandboxVolumes(ctx context.Context, sbx model.Sandbox) ([]cri.VolumeMount, error) {
	if len(sbx.Spec.Volumes) == 0 {
		return nil, nil
	}

	mounts := make([]cri.VolumeMount, 0, len(sbx.Spec.Volumes))
	for _, ref := range sbx.Spec.Volumes {
		hostPath := ""
		if a.Volumes != nil {
			a.cacheMu.RLock()
			vol, hasVol := a.volumes[ref.VolumeID]
			a.cacheMu.RUnlock()
			if hasVol {
				p, err := a.ensureVolumeLocal(ctx, vol)
				if err != nil {
					return nil, err
				}
				hostPath = p
			}
		}
		mounts = append(mounts, cri.VolumeMount{
			ID:        ref.VolumeID,
			HostPath:  hostPath,
			MountPath: ref.MountPath,
			ReadOnly:  ref.ReadOnly,
		})
	}
	return mounts, nil
}

func (a *Agent) buildSandboxNetworkAttachment(sandboxID string) (cri.NetworkAttachment, model.SandboxEndpoints, bool) {
	a.cacheMu.RLock()
	var ep model.NetworkEndpoint
	var hasEP bool
	for _, candidate := range a.endpoints {
		if candidate.Spec.SandboxID == sandboxID && candidate.Spec.NodeID == a.Config.NodeID && !candidate.IsDeleting() {
			ep = candidate
			hasEP = true
			break
		}
	}
	var nw model.Network
	var hasNW bool
	if hasEP {
		nw, hasNW = a.networks[ep.Spec.NetworkID]
	}
	a.cacheMu.RUnlock()

	if !hasEP {
		return cri.NetworkAttachment{}, model.SandboxEndpoints{}, false
	}

	var hostIf string
	if a.CNI != nil {
		hostIf, _ = a.CNI.HostInterface(sandboxID)
	}

	att := cri.NetworkAttachment{
		IP:      ep.Spec.IP,
		MAC:     ep.Spec.MAC,
		Gateway: ep.Spec.Gateway,
	}
	if hasNW {
		att.CIDR = nw.Spec.CIDR
		att.MTU = nw.Spec.MTU
		if att.Gateway == "" {
			att.Gateway = nw.Spec.Gateway
		}
		if nw.Spec.VNI > 0 {
			att.BridgeName = fmt.Sprintf("cmpbr-%d", nw.Spec.VNI)
		}
	}
	if strings.HasPrefix(hostIf, "cmpveth-") {
		att.VethName = hostIf
	} else if hostIf != "" {
		att.TapName = hostIf
	} else if att.BridgeName != "" {
		a.cacheMu.RLock()
		sbx, hasSbx := a.sandboxes[sandboxID]
		a.cacheMu.RUnlock()
		if hasSbx && sbx.Spec.Runtime == model.RuntimePodman {
			att.VethName = cni.VethName(sandboxID)
		}
	}
	if att.Gateway != "" {
		att.DNS = []string{att.Gateway}
	}

	eps := model.SandboxEndpoints{
		OverlayIP: ep.Spec.IP,
		MAC:       ep.Spec.MAC,
		Gateway:   att.Gateway,
	}
	return att, eps, true
}

func (a *Agent) buildSandboxConfig(sbx model.Sandbox, rootfsPath string, mounts []cri.VolumeMount, netAttach cri.NetworkAttachment) cri.SandboxConfig {
	res := sbx.Spec.Resources.Limits
	if res.IsZero() {
		res = sbx.Spec.Resources.Requests
	}
	imageRef := sbx.Spec.ImageRef
	if strings.TrimSpace(imageRef) == "" && sbx.Spec.Runtime == model.RuntimePodman {
		imageRef = podman.DefaultImageRef
	}
	return cri.SandboxConfig{
		ID:            sbx.ID,
		Name:          sbx.Name,
		TenantID:      sbx.TenantID,
		Resources:     res,
		RootfsPath:    rootfsPath,
		ImageRef:      imageRef,
		Volumes:       mounts,
		Network:       netAttach,
		StartupScript: sbx.Spec.StartupScript,
		StateDir:      a.Config.StateDir,
		Labels:        sbx.Labels,
	}
}

func (a *Agent) reportSandboxStatus(ctx context.Context, sbx model.Sandbox, next model.SandboxStatus) error {
	if sandboxStatusEquivalent(sbx.Status, next) {
		return nil
	}
	newRV, err := a.client.ReportStatus(ctx, model.KindSandbox, sbx.ID, sbx.ResourceVersion, next, next.Phase)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("report sandbox %s status: %w", sbx.ID, err)
	}

	a.cacheMu.Lock()
	if cur, exists := a.sandboxes[sbx.ID]; exists && cur.ResourceVersion == sbx.ResourceVersion {
		cur.ResourceVersion = newRV
		cur.Status = next
		a.sandboxes[sbx.ID] = cur
	}
	a.cacheMu.Unlock()
	return nil
}

func sandboxStatusEquivalent(a, b model.SandboxStatus) bool {
	if a.Phase != b.Phase ||
		a.ObservedGeneration != b.ObservedGeneration ||
		a.Reason != b.Reason ||
		a.Message != b.Message ||
		!reflect.DeepEqual(a.Endpoints, b.Endpoints) ||
		len(a.Conditions) != len(b.Conditions) {
		return false
	}
	for i := range a.Conditions {
		ca, cb := a.Conditions[i], b.Conditions[i]
		if ca.Type != cb.Type ||
			ca.Status != cb.Status ||
			ca.Reason != cb.Reason ||
			ca.Message != cb.Message ||
			ca.ObservedGeneration != cb.ObservedGeneration {
			return false
		}
	}
	return true
}

func (a *Agent) reconcileNetwork(ctx context.Context) error {
	if a.CNI == nil {
		return nil
	}

	a.cacheMu.RLock()
	networks := make([]model.Network, 0, len(a.networks))
	for _, nw := range a.networks {
		if !nw.IsDeleting() {
			networks = append(networks, nw)
		}
	}

	endpoints := make([]model.NetworkEndpoint, 0, len(a.endpoints))
	localEndpoints := make([]cni.LocalEndpointAttachment, 0)
	dnsRecords := make(map[string][]cni.DNSRecord)
	remoteAllowedByNode := make(map[string][]string)

	for _, ep := range a.endpoints {
		if ep.IsDeleting() {
			continue
		}
		endpoints = append(endpoints, ep)

		sbx, hasSbx := a.sandboxes[ep.Spec.SandboxID]
		if hasSbx && sbx.IsDeleting() {
			continue
		}

		sbxName := ep.Name
		if hasSbx && sbx.Name != "" {
			sbxName = sbx.Name
		}
		if sbxName == "" {
			sbxName = ep.Spec.SandboxID
		}
		if ep.Spec.IP != "" && ep.Spec.NetworkID != "" {
			dnsRecords[ep.Spec.NetworkID] = append(dnsRecords[ep.Spec.NetworkID], cni.DNSRecord{
				SandboxName: sbxName,
				IP:          ep.Spec.IP,
			})
		}

		if ep.Spec.NodeID == a.Config.NodeID {
			rtKind := model.RuntimeFirecracker
			if hasSbx && sbx.Spec.Runtime != "" {
				rtKind = sbx.Spec.Runtime
			}
			localEndpoints = append(localEndpoints, cni.LocalEndpointAttachment{
				SandboxID:   ep.Spec.SandboxID,
				SandboxName: sbxName,
				NetworkID:   ep.Spec.NetworkID,
				Runtime:     rtKind,
				IP:          ep.Spec.IP,
				MAC:         ep.Spec.MAC,
				Gateway:     ep.Spec.Gateway,
			})
		} else if ep.Spec.NodeID != "" && ep.Spec.IP != "" {
			cidr := ep.Spec.IP
			if !strings.Contains(cidr, "/") {
				cidr += "/32"
			}
			remoteAllowedByNode[ep.Spec.NodeID] = append(remoteAllowedByNode[ep.Spec.NodeID], cidr)
		}
	}

	portForwards := make([]model.PortForward, 0, len(a.portForwards))
	for _, pf := range a.portForwards {
		if pf.IsDeleting() {
			continue
		}
		if pf.Spec.NodeID == "" || pf.Spec.NodeID == a.Config.NodeID {
			portForwards = append(portForwards, pf)
		}
	}

	wgPeers := make([]cni.WireGuardPeer, 0, len(a.nodes))
	for _, node := range a.nodes {
		if node.ID == a.Config.NodeID || node.IsDeleting() {
			continue
		}
		if strings.TrimSpace(node.Status.WireGuardPubKey) == "" {
			continue
		}
		allowed := make([]string, 0, 1+len(remoteAllowedByNode[node.ID]))
		allowed = append(allowed, cni.WireGuardMeshHostCIDR(node.ID))
		allowed = append(allowed, remoteAllowedByNode[node.ID]...)
		wgPeers = append(wgPeers, cni.WireGuardPeer{
			NodeID:     node.ID,
			PublicKey:  node.Status.WireGuardPubKey,
			Endpoint:   node.Status.WireGuardEndpoint,
			AllowedIPs: allowed,
		})
	}
	a.cacheMu.RUnlock()

	// Resolve live container netns PIDs for local Podman endpoints outside cacheMu.
	if a.CRI != nil {
		if podmanRT, ok := a.CRI.Get(model.RuntimePodman); ok {
			for i := range localEndpoints {
				if localEndpoints[i].Runtime == model.RuntimePodman {
					if st, err := podmanRT.Status(ctx, localEndpoints[i].SandboxID); err == nil && st.PID > 0 {
						localEndpoints[i].NetnsPID = st.PID
					}
				}
			}
		}
	}

	desired := cni.DesiredState{
		NodeID:          a.Config.NodeID,
		HostUplinkIface: a.Config.HostUplinkIface,
		Networks:        networks,
		Endpoints:       endpoints,
		LocalEndpoints:  localEndpoints,
		PortForwards:    portForwards,
		WireGuardPeers:  wgPeers,
		DNSRecords:      dnsRecords,
	}
	return a.CNI.Reconcile(ctx, desired)
}

func (a *Agent) reconcileVolume(ctx context.Context, volumeID string) error {
	if a.Volumes == nil {
		return nil
	}

	a.cacheMu.RLock()
	vol, ok := a.volumes[volumeID]
	a.cacheMu.RUnlock()
	if !ok {
		return nil
	}
	if vol.Binding != nil && vol.Binding.NodeID != a.Config.NodeID {
		return nil
	}
	if vol.Binding == nil && vol.Spec.NodeAffinity != "" && vol.Spec.NodeAffinity != a.Config.NodeID {
		return nil
	}

	drv, err := a.volumeDriverFor(vol)
	if err != nil {
		return err
	}

	if vol.IsDeleting() {
		if err := drv.Delete(ctx, vol.ID); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete volume %s: %w", vol.ID, err)
		}
		if vol.HasFinalizer(model.FinalizerStorageCleanup) {
			newRV, err := a.client.RemoveFinalizer(ctx, model.KindVolume, vol.ID, vol.ResourceVersion, model.FinalizerStorageCleanup)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return nil
				}
				return fmt.Errorf("remove volume finalizer %s: %w", vol.ID, err)
			}
			a.cacheMu.Lock()
			if cur, exists := a.volumes[vol.ID]; exists && cur.ResourceVersion == vol.ResourceVersion {
				cur.ResourceVersion = newRV
				cur.RemoveFinalizer(model.FinalizerStorageCleanup)
				a.volumes[vol.ID] = cur
			}
			a.cacheMu.Unlock()
		}
		return nil
	}

	if _, err := a.ensureVolumeLocal(ctx, vol); err != nil {
		return err
	}

	next := vol.Status
	next.Phase = "Bound"
	next.ActualSizeMB = vol.Spec.SizeMB
	next.ObservedGeneration = vol.Generation
	model.SetCondition(&next.Conditions, model.Condition{
		Type:               condStorageReady,
		Status:             model.ConditionTrue,
		Reason:             "Provisioned",
		ObservedGeneration: vol.Generation,
	})

	if vol.Status.Phase == next.Phase &&
		vol.Status.ActualSizeMB == next.ActualSizeMB &&
		vol.Status.ObservedGeneration == next.ObservedGeneration {
		return nil
	}

	newRV, err := a.client.ReportStatus(ctx, model.KindVolume, vol.ID, vol.ResourceVersion, next, next.Phase)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("report volume %s status: %w", vol.ID, err)
	}
	a.cacheMu.Lock()
	if cur, exists := a.volumes[vol.ID]; exists && cur.ResourceVersion == vol.ResourceVersion {
		cur.ResourceVersion = newRV
		cur.Status = next
		a.volumes[vol.ID] = cur
	}
	a.cacheMu.Unlock()
	return nil
}

func (a *Agent) volumeDriverFor(vol model.Volume) (csi.VolumeDriver, error) {
	if vol.Binding != nil && strings.TrimSpace(vol.Binding.Driver) != "" {
		if drv, err := a.Volumes.Driver(vol.Binding.Driver); err == nil {
			return drv, nil
		}
	}
	return a.Volumes.DriverForClass(vol.Spec.StorageClass)
}

func (a *Agent) ensureVolumeLocal(ctx context.Context, vol model.Volume) (string, error) {
	drv, err := a.volumeDriverFor(vol)
	if err != nil {
		return "", err
	}
	path := drv.Path(vol.ID)
	if path != "" {
		if _, statErr := os.Stat(path); statErr == nil {
			if vol.Status.ActualSizeMB > 0 && vol.Spec.SizeMB > vol.Status.ActualSizeMB {
				if err := drv.Resize(ctx, vol.ID, vol.Spec.SizeMB); err != nil {
					return "", fmt.Errorf("resize volume %s: %w", vol.ID, err)
				}
			}
			return path, nil
		}
	}
	return drv.Create(ctx, vol.ID, vol.Spec.SizeMB)
}

func (a *Agent) reconcileVolumeSnapshot(ctx context.Context, snapID string) error {
	if a.Volumes == nil {
		return nil
	}

	a.cacheMu.RLock()
	snap, ok := a.volumeSnapshots[snapID]
	var vol model.Volume
	var hasVol bool
	if ok && snap.Spec.VolumeID != "" {
		vol, hasVol = a.volumes[snap.Spec.VolumeID]
	}
	a.cacheMu.RUnlock()

	if !ok || snap.IsDeleting() {
		return nil
	}
	if snap.Spec.NodeID != a.Config.NodeID {
		return nil
	}
	if snap.Status.Phase == "Ready" {
		return nil
	}

	var drv csi.VolumeDriver
	var err error
	if hasVol {
		drv, err = a.volumeDriverFor(vol)
	} else {
		drv, err = a.Volumes.DriverForClass("")
	}
	if err != nil {
		return fmt.Errorf("resolve volume driver for snapshot %s: %w", snap.ID, err)
	}

	meta, err := drv.Snapshot(ctx, snap.Spec.VolumeID, snap.ID)
	if err != nil {
		return fmt.Errorf("snapshot volume %s (%s): %w", snap.Spec.VolumeID, snap.ID, err)
	}

	sizeMB := (meta.SizeBytes + (1024*1024 - 1)) / (1024 * 1024)
	if meta.SizeBytes > 0 && sizeMB == 0 {
		sizeMB = 1
	}

	next := snap.Status
	next.Phase = "Ready"
	next.SizeMB = sizeMB
	next.Digest = meta.Digest
	model.SetCondition(&next.Conditions, model.Condition{
		Type:               condStorageReady,
		Status:             model.ConditionTrue,
		Reason:             "Ready",
		ObservedGeneration: snap.Generation,
	})

	newRV, err := a.client.ReportStatus(ctx, model.KindVolumeSnapshot, snap.ID, snap.ResourceVersion, next, next.Phase)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return fmt.Errorf("report volume snapshot %s status: %w", snap.ID, err)
	}

	a.cacheMu.Lock()
	if cur, exists := a.volumeSnapshots[snap.ID]; exists && cur.ResourceVersion == snap.ResourceVersion {
		cur.ResourceVersion = newRV
		cur.Status = next
		a.volumeSnapshots[snap.ID] = cur
	}
	a.cacheMu.Unlock()
	return nil
}

func (a *Agent) reconcileArtifact(_ context.Context, _ string) error {
	if a.Artifacts == nil {
		return nil
	}
	_, err := a.Artifacts.EvictUnderPressure()
	return err
}
