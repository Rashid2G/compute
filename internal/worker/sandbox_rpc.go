package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/dns"
	"github.com/Rashid2G/compute/internal/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	podmanruntime "github.com/Rashid2G/compute/internal/runtime/podman"
	qemuruntime "github.com/Rashid2G/compute/internal/runtime/qemu"
	"github.com/Rashid2G/compute/internal/sandbox"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/Rashid2G/compute/pkg/api"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const driverStateMetaKey = "_compute_runtime"

type driverRuntimeState struct {
	Image             string   `json:"image,omitempty"`
	Dir               string   `json:"dir,omitempty"`
	RuntimeID         string   `json:"runtime_id,omitempty"`
	ConsolePath       string   `json:"console_path,omitempty"`
	SerialSock        string   `json:"serial_sock,omitempty"`
	ConfigPath        string   `json:"config_path,omitempty"`
	BaseRootfs        string   `json:"base_rootfs,omitempty"`
	VsockCID          uint32   `json:"vsock_cid,omitempty"`
	AuthorizedSSHKeys []string `json:"authorized_ssh_keys,omitempty"`
}

func collectDriverAuthorizedKeys(embedded string, extra []string, workerKeyPath string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(extra)+2)
	add := func(raw string) {
		for _, line := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
			k := strings.TrimSpace(line)
			if k == "" {
				continue
			}
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	add(embedded)
	for _, k := range extra {
		add(k)
	}
	if strings.TrimSpace(workerKeyPath) != "" {
		if pubBytes, err := os.ReadFile(workerKeyPath + ".pub"); err == nil {
			add(string(pubBytes))
		}
	}
	return out
}

func isDriverManagedRuntimeKind(kind cruntime.Kind) bool {
	return kind == cruntime.KindPodman || kind == cruntime.KindQEMU
}

func isDriverManagedVM(v *db.VM) bool {
	if v == nil {
		return false
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return false
	}
	return isDriverManagedRuntimeKind(kind)
}

func workerVMIdentifier(v *db.VM) string {
	if v == nil {
		return ""
	}
	if strings.TrimSpace(v.InternalID) != "" {
		return strings.TrimSpace(v.InternalID)
	}
	return strings.TrimSpace(v.ID)
}

func splitRuntimeConfigJSON(raw string) (map[string]any, driverRuntimeState) {
	userCfg := map[string]any{}
	var st driverRuntimeState
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return userCfg, st
	}
	var all map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &all); err != nil {
		return userCfg, st
	}
	if stRaw, ok := all[driverStateMetaKey]; ok {
		_ = json.Unmarshal(stRaw, &st)
		delete(all, driverStateMetaKey)
	}
	for k, v := range all {
		var decoded any
		if err := json.Unmarshal(v, &decoded); err == nil {
			userCfg[k] = decoded
		}
	}
	return userCfg, st
}

func mergeRuntimeConfigJSON(userCfg map[string]any, st driverRuntimeState) string {
	merged := make(map[string]any, len(userCfg)+1)
	for k, v := range userCfg {
		if k == driverStateMetaKey {
			continue
		}
		merged[k] = v
	}
	merged[driverStateMetaKey] = st
	b, err := json.Marshal(merged)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func buildDriverMetadata(kind cruntime.Kind, userCfg map[string]any, st driverRuntimeState, startupScript string) map[string]string {
	meta := make(map[string]string)
	switch kind {
	case cruntime.KindPodman:
		if len(userCfg) > 0 {
			if b, err := json.Marshal(userCfg); err == nil {
				meta["runtime_config"] = string(b)
			}
			if cm, ok := userCfg["console_mode"].(string); ok && strings.TrimSpace(cm) != "" {
				meta["console_mode"] = strings.TrimSpace(cm)
			}
		}
		if st.Image != "" {
			meta["podman.image"] = st.Image
		}
	case cruntime.KindQEMU:
		for k, v := range userCfg {
			if v == nil {
				continue
			}
			switch tv := v.(type) {
			case string:
				meta[k] = tv
			case bool:
				if tv {
					meta[k] = "true"
				} else {
					meta[k] = "false"
				}
			default:
				meta[k] = fmt.Sprintf("%v", tv)
			}
		}
		if st.SerialSock != "" {
			meta["serial_sock"] = st.SerialSock
		}
		if st.BaseRootfs != "" {
			meta["base_rootfs"] = st.BaseRootfs
		}
		if strings.TrimSpace(startupScript) != "" {
			meta["startup_script"] = startupScript
		}
	}
	return meta
}

func (c *Client) workerVMsDir(mgr *vm.Manager) string {
	if strings.TrimSpace(c.Config.VMsDir) != "" {
		return strings.TrimSpace(c.Config.VMsDir)
	}
	if mgr != nil && mgr.GetStorageManager() != nil {
		return strings.TrimSpace(mgr.GetStorageManager().GetConfig().VMsDir)
	}
	return ""
}

func (c *Client) workerSSHKeyPath(mgr *vm.Manager) string {
	if strings.TrimSpace(c.Config.SSHKeyPath) != "" {
		return strings.TrimSpace(c.Config.SSHKeyPath)
	}
	if mgr != nil && mgr.GetStorageManager() != nil {
		return strings.TrimSpace(mgr.GetStorageManager().GetConfig().SSHKeyPath)
	}
	return ""
}

func (c *Client) buildDriverNetAttachment(v *db.VM, kind cruntime.Kind, mgr *vm.Manager) *cruntime.NetAttachment {
	if mgr == nil || mgr.GetNetworkManager() == nil {
		return nil
	}
	netCfg := mgr.GetNetworkManager().GetConfig()
	gateway := netCfg.GatewayIP
	if gateway == "" {
		gateway = mgr.GetNetworkManager().GetGatewayIP()
	}
	cidr := ""
	if v.IPAddress != "" && v.IPAddress != "dhcp" {
		prefixLen := 24
		if _, subnet, err := net.ParseCIDR(netCfg.SubnetCIDR); err == nil && subnet != nil {
			ones, _ := subnet.Mask.Size()
			if ones > 0 {
				prefixLen = ones
			}
		}
		cidr = fmt.Sprintf("%s/%d", v.IPAddress, prefixLen)
	}
	dnsServers := []string{"1.1.1.1", "8.8.8.8"}
	if gateway != "" && net.ParseIP(gateway) != nil {
		dnsServers = append([]string{gateway}, dnsServers...)
	}

	att := &cruntime.NetAttachment{
		BridgeName: netCfg.BridgeName,
		IP:         v.IPAddress,
		CIDR:       cidr,
		Gateway:    gateway,
		MAC:        v.MACAddress,
		DNSServers: dnsServers,
	}
	if kind == cruntime.KindQEMU {
		att.TAPName = v.TAPDevice
	}
	return att
}

func (c *Client) buildDriverSandboxInstance(v *db.VM, kind cruntime.Kind, mgr *vm.Manager) *cruntime.SandboxInstance {
	id := workerVMIdentifier(v)
	userCfg, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
	dir := st.Dir
	if dir == "" && v.DiskPath != "" {
		dir = filepath.Dir(v.DiskPath)
	}
	if dir == "" {
		if vmsDir := c.workerVMsDir(mgr); vmsDir != "" {
			dir = filepath.Join(vmsDir, id)
		}
	}

	meta := buildDriverMetadata(kind, userCfg, st, v.StartupScript)
	if kind == cruntime.KindPodman && v.TAPDevice != "" {
		meta["host_veth"] = v.TAPDevice
	}

	handle := cruntime.RuntimeHandle{
		PID:         v.PID,
		RuntimeID:   st.RuntimeID,
		SocketPath:  v.SocketPath,
		ConsolePath: st.ConsolePath,
		VsockCID:    st.VsockCID,
	}
	if kind == cruntime.KindPodman && handle.RuntimeID == "" {
		handle.RuntimeID = podmanruntime.ContainerName(id)
	}
	if kind == cruntime.KindQEMU && handle.ConsolePath == "" {
		if st.SerialSock != "" {
			handle.ConsolePath = st.SerialSock
		} else if dir != "" {
			handle.ConsolePath = filepath.Join(dir, "serial.sock")
		}
	}

	inst := &cruntime.SandboxInstance{
		ID:         id,
		Kind:       kind,
		Dir:        dir,
		RootfsPath: v.RootfsPath,
		Handle:     handle,
		Metadata:   meta,
		CreatedAt:  v.CreatedAt,
	}
	if v.IPAddress != "" || v.TAPDevice != "" {
		inst.Net = c.buildDriverNetAttachment(v, kind, mgr)
	}
	return inst
}

func (c *Client) resolveWorkerQEMUImagePath(ctx context.Context, mgr *vm.Manager, req vm.CreateRequest, normalizedImage string) (string, error) {
	st := mgr.GetStore()
	if st != nil {
		if req.Template != "" {
			if tpl, err := st.GetTemplate(ctx, req.Template); err == nil && tpl != nil && tpl.DiskPath != "" {
				if _, statErr := os.Stat(tpl.DiskPath); statErr == nil {
					return tpl.DiskPath, nil
				}
			}
		}
		if imgRec, err := st.GetImage(ctx, normalizedImage); err == nil && imgRec != nil && imgRec.RootfsPath != "" {
			if _, statErr := os.Stat(imgRec.RootfsPath); statErr == nil {
				return imgRec.RootfsPath, nil
			}
		}
		if tplRec, err := st.GetTemplate(ctx, normalizedImage); err == nil && tplRec != nil && tplRec.DiskPath != "" {
			if _, statErr := os.Stat(tplRec.DiskPath); statErr == nil {
				return tplRec.DiskPath, nil
			}
		}
	}

	if strings.HasPrefix(strings.ToLower(normalizedImage), "file://") {
		p := strings.TrimPrefix(normalizedImage, "file://")
		if _, err := os.Stat(p); err == nil {
			return filepath.Clean(p), nil
		}
	}
	if filepath.IsAbs(normalizedImage) {
		if _, err := os.Stat(normalizedImage); err == nil {
			return filepath.Clean(normalizedImage), nil
		}
	}

	var searchDirs []string
	if mgr.GetStorageManager() != nil {
		scfg := mgr.GetStorageManager().GetConfig()
		if scfg.BaseImagesDir != "" {
			searchDirs = append(searchDirs, scfg.BaseImagesDir)
		}
		if scfg.TemplatesDir != "" {
			searchDirs = append(searchDirs, scfg.TemplatesDir)
		}
	} else if c.Config.ImagesDir != "" {
		searchDirs = append(searchDirs, c.Config.ImagesDir)
	}

	candidates := []string{
		normalizedImage,
		normalizedImage + ".qcow2",
		normalizedImage + ".img",
		normalizedImage + ".raw",
		normalizedImage + ".ext4",
	}
	if normalizedImage == config.DefaultQEMUImageName || normalizedImage == config.DefaultImageName {
		candidates = append(candidates,
			"ubuntu-24.04-cloudimg.qcow2",
			"ubuntu-24.04-cloudimg.img",
			"ubuntu-24.04-server-cloudimg-amd64.img",
			"ubuntu-24.04-server-cloudimg-arm64.img",
			"ubuntu-24.04-minimal-cloudimg-amd64.img",
			"noble-server-cloudimg-amd64.img",
			"noble-server-cloudimg-arm64.img",
			"ubuntu-24.04.qcow2",
		)
	}

	for _, dir := range searchDirs {
		for _, cand := range candidates {
			full := filepath.Join(dir, cand)
			if fi, err := os.Stat(full); err == nil && !fi.IsDir() {
				return full, nil
			}
		}
	}

	// ISO-only boot is valid for QEMU when runtime_config.iso_path is supplied.
	if isoPath, ok := req.RuntimeConfig["iso_path"].(string); ok && strings.TrimSpace(isoPath) != "" {
		iso := filepath.Clean(strings.TrimSpace(isoPath))
		fi, err := os.Stat(iso)
		if err != nil {
			return "", fmt.Errorf("qemu iso_path %q not accessible: %w", iso, err)
		}
		if fi.IsDir() {
			return "", fmt.Errorf("qemu iso_path %q is a directory, expected an ISO file", iso)
		}
		return "", nil
	}

	baseDir := c.Config.ImagesDir
	if len(searchDirs) > 0 {
		baseDir = searchDirs[0]
	}
	return "", fmt.Errorf("qemu image %q not found in %s (download a cloud image e.g. `curl -fSL -o %s/ubuntu-24.04-cloudimg.img https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img` or pass runtime_config.iso_path)", normalizedImage, baseDir, baseDir)
}

func (c *Client) createDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, req vm.CreateRequest, kind cruntime.Kind) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker runtime %q is unavailable: sandbox service not initialized", kind)
	}
	st := mgr.GetStore()
	if st == nil {
		return nil, fmt.Errorf("worker store not available")
	}

	ownerID := strings.TrimSpace(req.OwnerID)
	if ownerID == "" {
		ownerID = "default"
	}

	uid := uuid.New().String()
	cleanU := strings.ReplaceAll(uid, "-", "")
	internalID := fmt.Sprintf("ins_%s", cleanU[:16])

	name := strings.TrimSpace(req.Name)
	if name != "" {
		if !dns.ValidLabel(name) {
			return nil, fmt.Errorf("invalid sandbox name %q: names must be lowercase letters, digits, and dashes (a DNS label, max %d chars)", name, dns.MaxLabelLength)
		}
		if existing, _ := st.GetVMByOwner(ctx, ownerID, name); existing != nil {
			return nil, fmt.Errorf("a VM named %q already exists for owner %q", name, ownerID)
		}
	} else {
		name = "sbx-" + cleanU[:8]
	}
	externalID := name

	// Map tier shorthand if provided.
	if req.Tier != "" && req.VCPUs <= 0 {
		switch strings.ToLower(strings.TrimSpace(req.Tier)) {
		case "1vcpu", "1", "micro", "nano":
			req.VCPUs = 1
			if req.MemoryMB <= 0 {
				req.MemoryMB = 2048
			}
		case "2vcpu", "2", "small", "standard":
			req.VCPUs = 2
			if req.MemoryMB <= 0 {
				req.MemoryMB = 4096
			}
		case "4vcpu", "4", "medium", "compute", "default":
			req.VCPUs = 4
			if req.MemoryMB <= 0 {
				req.MemoryMB = 8192
			}
		default:
			return nil, fmt.Errorf("invalid tier '%s': supported tiers are '1vcpu', '2vcpu', or '4vcpu'", req.Tier)
		}
	}

	diskMB := req.DiskMB
	if diskMB <= 0 && req.DiskGB > 0 {
		diskMB = req.DiskGB * 1024
	}
	vcpus, memoryMB, diskMB, specErr := config.ValidateAndNormalizeSpecsForRuntime(string(kind), req.VCPUs, req.MemoryMB, diskMB)
	if specErr != nil {
		return nil, specErr
	}

	normalizedImage, imgErr := config.ValidateImageForRuntime(string(kind), req.Image)
	if imgErr != nil {
		return nil, imgErr
	}

	var qemuBasePath string
	var qemuCloneDisk string
	if kind == cruntime.KindQEMU {
		if cloneDisk, ok := req.RuntimeConfig["clone_from_disk"].(string); ok && strings.TrimSpace(cloneDisk) != "" {
			qemuCloneDisk = filepath.Clean(strings.TrimSpace(cloneDisk))
		} else {
			var rErr error
			qemuBasePath, rErr = c.resolveWorkerQEMUImagePath(ctx, mgr, req, normalizedImage)
			if rErr != nil {
				return nil, rErr
			}
		}
	}

	var embeddedPubKey, embeddedKeyName string
	if strings.TrimSpace(req.SSHPublicKey) != "" {
		embeddedPubKey = strings.TrimSpace(req.SSHPublicKey)
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(embeddedPubKey)); err != nil {
			return nil, fmt.Errorf("invalid ssh_public_key: %w", err)
		}
		embeddedKeyName = "custom"
	}

	var ip, mac string
	if netMgr := mgr.GetNetworkManager(); netMgr != nil {
		usedIPs, err := st.GetAllocatedIPs(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch used IPs: %w", err)
		}
		if gw := netMgr.GetGatewayIP(); gw != "" {
			usedIPs[gw] = true
		}
		if bIP, _, err := net.ParseCIDR(netMgr.GetConfig().BridgeIP); err == nil {
			usedIPs[bIP.String()] = true
		}
		if req.IPAddress != "" && !strings.EqualFold(req.IPAddress, "dhcp") {
			if err := netMgr.ValidateIP(req.IPAddress, usedIPs); err != nil {
				return nil, fmt.Errorf("invalid requested IP: %w", err)
			}
			ip = req.IPAddress
			if req.MACAddress != "" {
				mac = req.MACAddress
			} else {
				mac = network.GenerateMAC(net.ParseIP(ip))
			}
		} else {
			ip, mac, err = netMgr.AllocateIP(usedIPs)
			if err != nil {
				return nil, fmt.Errorf("allocate IP: %w", err)
			}
			if req.MACAddress != "" {
				mac = req.MACAddress
			}
		}
	}

	networkIsolation := db.NetworkIsolationIsolated
	if strings.TrimSpace(req.NetworkIsolation) != "" {
		if norm, ok := db.NormalizeNetworkIsolation(req.NetworkIsolation); ok {
			networkIsolation = norm
		} else {
			return nil, fmt.Errorf("invalid network_isolation %q", req.NetworkIsolation)
		}
	}

	userCfg := map[string]any{}
	for k, v := range req.RuntimeConfig {
		if k == "clone_from_disk" || k == driverStateMetaKey {
			continue
		}
		userCfg[k] = v
	}

	sandboxDir := ""
	if vmsDir := c.workerVMsDir(mgr); vmsDir != "" {
		sandboxDir = filepath.Join(vmsDir, internalID)
	}

	allAuthKeys := collectDriverAuthorizedKeys(embeddedPubKey, req.AuthorizedSSHKeys, c.workerSSHKeyPath(mgr))
	sshPubKey := strings.Join(allAuthKeys, "\n")

	tmpVM := &db.VM{
		ID:         externalID,
		InternalID: internalID,
		IPAddress:  ip,
		MACAddress: mac,
	}
	meta := buildDriverMetadata(kind, userCfg, driverRuntimeState{Image: normalizedImage}, req.StartupScript)
	if qemuCloneDisk != "" {
		meta["clone_from_disk"] = qemuCloneDisk
	}
	spec := cruntime.SandboxSpec{
		ID:           internalID,
		Name:         name,
		Kind:         kind,
		VCPUs:        vcpus,
		MemoryMB:     memoryMB,
		DiskSizeMB:   int64(diskMB),
		Image:        normalizedImage,
		RootfsPath:   qemuBasePath,
		RootDir:      sandboxDir,
		SSHPublicKey: sshPubKey,
		Net:          c.buildDriverNetAttachment(tmpVM, kind, mgr),
		Metadata:     meta,
	}

	prep, err := svc.Prepare(ctx, spec)
	if err != nil {
		return nil, err
	}

	var tapDev, socketPath, rootfsPath, diskPath string
	drState := driverRuntimeState{
		Image:             normalizedImage,
		Dir:               prep.Dir,
		AuthorizedSSHKeys: allAuthKeys,
	}
	switch kind {
	case cruntime.KindPodman:
		tapDev = podmanruntime.HostVethName(internalID)
		rootfsPath = normalizedImage
		drState.RuntimeID = podmanruntime.ContainerName(internalID)
		drState.ConsolePath = drState.RuntimeID
	case cruntime.KindQEMU:
		tapDev = fmt.Sprintf("cmptap-%s", cleanU[:8])
		socketPath = prep.SocketPath
		rootfsPath = prep.RootfsPath
		diskPath = prep.RootfsPath
		drState.SerialSock = prep.Metadata["serial_sock"]
		drState.ConsolePath = drState.SerialSock
		drState.ConfigPath = prep.ConfigPath
		drState.BaseRootfs = prep.Metadata["base_rootfs"]
		drState.VsockCID = prep.VsockCID
	}

	publicIPEnabled := true
	if req.PublicIP != nil {
		publicIPEnabled = *req.PublicIP
	} else if req.PublicIPEnabled != nil {
		publicIPEnabled = *req.PublicIPEnabled
	} else if req.DedicatedIP != nil {
		publicIPEnabled = *req.DedicatedIP
	}
	publicIP := ""
	if publicIPEnabled {
		publicIP = ip
	}
	protected := false
	if req.Protected != nil {
		protected = *req.Protected
	}
	poolID := strings.TrimSpace(req.PoolID)
	if poolID == "" {
		poolID = "default"
	}

	rec := &db.VM{
		ID:                externalID,
		InternalID:        internalID,
		OwnerID:           ownerID,
		Name:              name,
		Status:            db.StatusCreated,
		Runtime:           string(kind),
		RuntimeConfigJSON: mergeRuntimeConfigJSON(userCfg, drState),
		NetworkID:         strings.TrimSpace(req.NetworkID),
		ProjectKey:        strings.TrimSpace(req.ProjectKey),
		EnvHash:           strings.TrimSpace(req.EnvHash),
		Protected:         protected,
		Description:       strings.TrimSpace(req.Description),
		StartupScript:     req.StartupScript,
		PoolID:            poolID,
		WorkerID:          "nod_host_local",
		VCPUs:             vcpus,
		MemoryMB:          memoryMB,
		DiskMB:            diskMB,
		IPAddress:         ip,
		PublicIP:          publicIP,
		PublicIPEnabled:   publicIPEnabled,
		NetworkIsolation:  networkIsolation,
		MACAddress:        mac,
		TAPDevice:         tapDev,
		RootfsPath:        rootfsPath,
		KernelPath:        "",
		DiskPath:          diskPath,
		SocketPath:        socketPath,
		SSHKeyName:        embeddedKeyName,
		SSHPublicKey:      embeddedPubKey,
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	}

	if err := st.SaveVM(ctx, rec); err != nil {
		_ = svc.Delete(context.WithoutCancel(ctx), c.buildDriverSandboxInstance(rec, kind, mgr))
		return nil, err
	}

	return rec, nil
}

func (c *Client) startDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM, extraAuthKeys ...string) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}

	id := workerVMIdentifier(v)
	userCfg, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
	meta := buildDriverMetadata(kind, userCfg, st, v.StartupScript)
	if kind == cruntime.KindPodman {
		if meta["podman.image"] == "" {
			meta["podman.image"] = v.RootfsPath
		}
		meta["podman.name"] = v.Name
		if v.VCPUs > 0 {
			meta["podman.vcpus"] = fmt.Sprintf("%d", v.VCPUs)
		}
		if v.MemoryMB > 0 {
			meta["podman.memory_mb"] = fmt.Sprintf("%d", v.MemoryMB)
		}
		if v.DiskMB > 0 {
			meta["podman.disk_size_mb"] = fmt.Sprintf("%d", v.DiskMB)
		}
	} else if kind == cruntime.KindQEMU {
		if v.VCPUs > 0 {
			meta["vcpus"] = fmt.Sprintf("%d", v.VCPUs)
		}
		if v.MemoryMB > 0 {
			meta["memory_mb"] = fmt.Sprintf("%d", v.MemoryMB)
		}
	}

	dir := st.Dir
	if dir == "" && v.DiskPath != "" {
		dir = filepath.Dir(v.DiskPath)
	}
	if dir == "" {
		if vmsDir := c.workerVMsDir(mgr); vmsDir != "" {
			dir = filepath.Join(vmsDir, id)
		}
	}

	var netAttach *cruntime.NetAttachment
	netMgr := mgr.GetNetworkManager()
	if netMgr != nil {
		if err := netMgr.EnsureNetwork(ctx); err == nil {
			netAttach = c.buildDriverNetAttachment(v, kind, mgr)
			if kind == cruntime.KindQEMU && v.TAPDevice != "" {
				// Tear down any stale TAP left behind by a previously crashed/SIGKILL'd
				// QEMU process so opening the TAP does not fail with EBUSY.
				curInst := c.buildDriverSandboxInstance(v, kind, mgr)
				if curState, sErr := svc.Status(ctx, curInst); sErr != nil || (!curState.Running && !curState.Paused) {
					_ = netMgr.RemoveTAP(ctx, v.TAPDevice)
				}
				if err := netMgr.SetupTAP(ctx, v.TAPDevice); err != nil {
					return nil, fmt.Errorf("setup TAP %s for QEMU sandbox: %w", v.TAPDevice, err)
				}
			}
		}
	}

	prep := &cruntime.PreparedSandbox{
		ID:         id,
		Kind:       kind,
		Dir:        dir,
		RootfsPath: v.RootfsPath,
		SocketPath: v.SocketPath,
		VsockCID:   st.VsockCID,
		ConfigPath: st.ConfigPath,
		Metadata:   meta,
	}
	if kind == cruntime.KindQEMU && dir != "" {
		prep.LogPath = filepath.Join(dir, "qemu.log")
		if prep.SocketPath == "" {
			prep.SocketPath = filepath.Join(dir, "qmp.sock")
		}
		if prep.ConfigPath == "" {
			candidate := filepath.Join(dir, "cidata.iso")
			if fi, statErr := os.Stat(candidate); statErr == nil && !fi.IsDir() {
				prep.ConfigPath = candidate
			}
		}
	}

	handle, err := svc.Start(ctx, prep, netAttach)
	if err != nil {
		if kind == cruntime.KindQEMU && netMgr != nil && v.TAPDevice != "" {
			_ = netMgr.RemoveTAP(context.WithoutCancel(ctx), v.TAPDevice)
		}
		return nil, err
	}

	v.Status = db.StatusRunning
	v.DesiredRunning = true
	v.PID = handle.PID
	if handle.SocketPath != "" {
		v.SocketPath = handle.SocketPath
	}
	st.RuntimeID = handle.RuntimeID
	if handle.ConsolePath != "" {
		st.ConsolePath = handle.ConsolePath
	}
	if handle.VsockCID > 0 {
		st.VsockCID = handle.VsockCID
	}
	if kind == cruntime.KindQEMU && st.ConsolePath != "" {
		st.SerialSock = st.ConsolePath
	}
	mergedKeys := collectDriverAuthorizedKeys(v.SSHPublicKey, append(append([]string(nil), st.AuthorizedSSHKeys...), extraAuthKeys...), c.workerSSHKeyPath(mgr))
	if len(mergedKeys) > 0 {
		st.AuthorizedSSHKeys = mergedKeys
	}
	v.RuntimeConfigJSON = mergeRuntimeConfigJSON(userCfg, st)
	v.UpdatedAt = time.Now().UTC()
	if store := mgr.GetStore(); store != nil {
		if err := store.SaveVM(ctx, v); err != nil {
			return nil, err
		}
	}
	if kind == cruntime.KindPodman {
		if len(mergedKeys) > 0 {
			if syncErr := c.syncDriverSSHKeys(ctx, mgr, svc, v, mergedKeys); syncErr != nil {
				log.Printf("[worker] warning: podman SSH key sync for %s: %v", v.Name, syncErr)
			}
		}
		if sshdErr := c.ensureDriverSSHD(ctx, mgr, svc, v); sshdErr != nil {
			log.Printf("[worker] warning: podman ensure sshd for %s: %v", v.Name, sshdErr)
		}
	}
	return v, nil
}

func (c *Client) syncDriverSSHKeys(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM, publicKeys []string) error {
	if svc == nil || v == nil {
		return nil
	}
	keys := collectDriverAuthorizedKeys(v.SSHPublicKey, publicKeys, c.workerSSHKeyPath(mgr))
	if len(keys) == 0 {
		return nil
	}
	payload := strings.Join(keys, "\n") + "\n"
	script := `set -e
if ! id -u compute >/dev/null 2>&1; then
  useradd -m -s /bin/bash compute 2>/dev/null || adduser -D -s /bin/sh compute 2>/dev/null || true
fi
usermod -p '*' compute 2>/dev/null || true
if [ -d /etc/sudoers.d ] && id -u compute >/dev/null 2>&1; then
  echo 'compute ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/compute
  chmod 0440 /etc/sudoers.d/compute
fi
KEYS="$(cat)"
if id -u compute >/dev/null 2>&1; then
  HOME_DIR="$(getent passwd compute | cut -d: -f6)"
  [ -n "$HOME_DIR" ] || HOME_DIR="/home/compute"
  mkdir -p "$HOME_DIR/.ssh"
  printf '%s\n' "$KEYS" > "$HOME_DIR/.ssh/authorized_keys"
  chown -R compute:compute "$HOME_DIR/.ssh"
  chmod 0700 "$HOME_DIR/.ssh"
  chmod 0600 "$HOME_DIR/.ssh/authorized_keys"
fi
mkdir -p /root/.ssh
printf '%s\n' "$KEYS" > /root/.ssh/authorized_keys
chmod 0700 /root/.ssh
chmod 0600 /root/.ssh/authorized_keys
`
	syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := c.execDriverSandbox(syncCtx, mgr, svc, v, vm.ExecRequest{Command: script, Timeout: 15}, strings.NewReader(payload))
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("sync ssh keys exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *Client) ensureDriverSSHD(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM) error {
	if svc == nil || v == nil {
		return nil
	}
	script := `if [ -x /usr/sbin/sshd ]; then
  mkdir -p /run/sshd /etc/ssh/sshd_config.d
  [ -f /etc/ssh/ssh_host_ed25519_key ] || ssh-keygen -A >/dev/null 2>&1 || true
  if [ ! -f /etc/ssh/sshd_config.d/compute.conf ]; then
    printf 'PubkeyAuthentication yes\nPermitRootLogin prohibit-password\nUsePAM no\n' > /etc/ssh/sshd_config.d/compute.conf
  fi
  if ! pgrep -x sshd >/dev/null 2>&1; then
    /usr/sbin/sshd
  fi
fi`
	sshdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := c.execDriverSandbox(sshdCtx, mgr, svc, v, vm.ExecRequest{Command: script, Timeout: 15}, nil)
	if err != nil {
		return err
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("ensure sshd exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

func (c *Client) stopDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	inst := c.buildDriverSandboxInstance(v, kind, mgr)
	if err := svc.Stop(ctx, inst, 10*time.Second); err != nil && !errors.Is(err, cruntime.ErrNotFound) {
		return nil, err
	}
	if kind == cruntime.KindQEMU && mgr.GetNetworkManager() != nil && v.TAPDevice != "" {
		_ = mgr.GetNetworkManager().RemoveTAP(ctx, v.TAPDevice)
	}
	v.Status = db.StatusStopped
	v.DesiredRunning = false
	v.PID = 0
	v.UpdatedAt = time.Now().UTC()
	if store := mgr.GetStore(); store != nil {
		if err := store.SaveVM(ctx, v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (c *Client) deleteDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM) error {
	if svc == nil {
		return fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return err
	}
	inst := c.buildDriverSandboxInstance(v, kind, mgr)
	if err := svc.Delete(ctx, inst); err != nil && !errors.Is(err, cruntime.ErrNotFound) {
		return err
	}
	if kind == cruntime.KindQEMU && mgr.GetNetworkManager() != nil && v.TAPDevice != "" {
		_ = mgr.GetNetworkManager().RemoveTAP(ctx, v.TAPDevice)
	}
	if vmsDir := c.workerVMsDir(mgr); inst.Dir != "" && vmsDir != "" {
		cleanBase := filepath.Clean(vmsDir)
		cleanDir := filepath.Clean(inst.Dir)
		if strings.HasPrefix(cleanDir, cleanBase+string(filepath.Separator)) {
			_ = os.RemoveAll(cleanDir)
		}
	}
	if store := mgr.GetStore(); store != nil {
		if err := store.DeleteVMByInternalID(ctx, workerVMIdentifier(v)); err != nil {
			return store.DeleteVM(ctx, v.ID)
		}
	}
	return nil
}

func (c *Client) execDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if !v.Status.IsActiveRunning() {
		return nil, fmt.Errorf("sandbox %s is not running (status: %s)", v.Name, v.Status)
	}

	var stdinBytes []byte
	if stdin != nil {
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, stdin); err != nil {
			return nil, fmt.Errorf("read stdin: %w", err)
		}
		stdinBytes = buf.Bytes()
	}

	timeout := time.Duration(req.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	inst := c.buildDriverSandboxInstance(v, kind, mgr)
	rtReq := cruntime.ExecRequest{
		Command: []string{"/bin/sh", "-c", req.Command},
		User:    strings.TrimSpace(req.User),
		Env:     req.Env,
		WorkDir: req.WorkDir,
		Stdin:   stdinBytes,
		Timeout: timeout,
	}

	res, err := svc.Exec(ctx, inst, rtReq)
	if err != nil {
		return nil, err
	}
	return &vm.ExecResponse{
		Stdout:     string(res.Stdout),
		Stderr:     string(res.Stderr),
		ExitCode:   res.ExitCode,
		DurationMs: res.Duration.Milliseconds(),
	}, nil
}

func (c *Client) cloneDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, src *db.VM, req vm.CreateRequest) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	if src == nil {
		return nil, fmt.Errorf("clone source not found")
	}
	kind, err := cruntime.NormalizeKind(src.Runtime)
	if err != nil {
		return nil, err
	}
	if kind != cruntime.KindQEMU {
		return nil, fmt.Errorf("%w: cloning/replication is not supported for %s sandboxes", cruntime.ErrUnsupported, kind)
	}

	srcUserCfg, srcState := splitRuntimeConfigJSON(src.RuntimeConfigJSON)
	srcDisk := strings.TrimSpace(src.DiskPath)
	if srcDisk == "" {
		srcDisk = strings.TrimSpace(src.RootfsPath)
	}
	if srcDisk == "" && srcState.Dir != "" {
		srcDisk = filepath.Join(srcState.Dir, "disk.qcow2")
	}
	if srcDisk == "" {
		return nil, fmt.Errorf("clone source QEMU sandbox %q has no disk image", src.Name)
	}
	if _, statErr := os.Stat(srcDisk); statErr != nil {
		return nil, fmt.Errorf("clone source QEMU disk %q not accessible: %w", srcDisk, statErr)
	}

	if src.Status == db.StatusRunning {
		syncCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = c.execDriverSandbox(syncCtx, mgr, svc, src, vm.ExecRequest{Command: "sync", Timeout: 8}, nil)
		cancel()
	}

	req.Runtime = string(kind)
	if strings.TrimSpace(req.Image) == "" && strings.TrimSpace(srcState.Image) != "" {
		req.Image = srcState.Image
	}
	if req.Tier == "" && req.VCPUs <= 0 && src.VCPUs > 0 {
		req.VCPUs = src.VCPUs
	}
	if req.MemoryMB <= 0 && src.MemoryMB > 0 {
		req.MemoryMB = src.MemoryMB
	}
	if req.DiskMB <= 0 && req.DiskGB <= 0 && src.DiskMB > 0 {
		req.DiskMB = src.DiskMB
	}
	if req.PublicIP == nil && req.PublicIPEnabled == nil && req.DedicatedIP == nil {
		pub := src.PublicIPEnabled
		req.PublicIP = &pub
		req.PublicIPEnabled = &pub
	}
	if strings.TrimSpace(req.NetworkIsolation) == "" && req.Isolated == nil && req.NetworkIsolated == nil {
		if norm, ok := db.NormalizeNetworkIsolation(src.NetworkIsolation); ok {
			req.NetworkIsolation = norm
		}
	}
	if req.Protected == nil {
		prot := src.Protected
		req.Protected = &prot
	}
	if req.StartupScript == "" && src.StartupScript != "" {
		req.StartupScript = src.StartupScript
	}
	if strings.TrimSpace(req.SSHPublicKey) == "" && strings.TrimSpace(req.SSHKeyID) == "" && strings.TrimSpace(src.SSHPublicKey) != "" {
		req.SSHPublicKey = src.SSHPublicKey
	}
	if strings.TrimSpace(req.PoolID) == "" {
		req.PoolID = src.PoolID
	}

	mergedCfg := make(map[string]any, len(srcUserCfg)+len(req.RuntimeConfig)+1)
	for k, v := range srcUserCfg {
		mergedCfg[k] = v
	}
	for k, v := range req.RuntimeConfig {
		mergedCfg[k] = v
	}
	mergedCfg["clone_from_disk"] = srcDisk
	req.RuntimeConfig = mergedCfg

	return c.createDriverSandbox(ctx, mgr, svc, req, kind)
}

func (c *Client) suspendDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if caps := svc.ProbeCapabilities(ctx); !caps[kind].SupportsSuspend {
		return nil, fmt.Errorf("%w: save-state/suspend is not supported for %s sandboxes", cruntime.ErrUnsupported, kind)
	}
	if v.Status != db.StatusRunning {
		return nil, fmt.Errorf("sandbox %q cannot be paused from status %q (must be running)", v.Name, v.Status)
	}

	inst := c.buildDriverSandboxInstance(v, kind, mgr)
	res, err := svc.Suspend(ctx, inst, cruntime.SuspendDest{Dir: inst.Dir})
	if err != nil {
		return nil, err
	}

	v.Status = db.StatusPaused
	v.DesiredRunning = false
	if res.SnapshotPath != "" {
		v.SnapshotPath = res.SnapshotPath
	}
	if res.MemFilePath != "" {
		v.MemFilePath = res.MemFilePath
	}
	v.UpdatedAt = time.Now().UTC()
	if store := mgr.GetStore(); store != nil {
		if err := store.SaveVM(ctx, v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (c *Client) resumeDriverSandbox(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM) (*db.VM, error) {
	if svc == nil {
		return nil, fmt.Errorf("worker sandbox service not initialized")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if caps := svc.ProbeCapabilities(ctx); !caps[kind].SupportsSuspend {
		return nil, fmt.Errorf("%w: resume is not supported for %s sandboxes", cruntime.ErrUnsupported, kind)
	}
	if v.Status != db.StatusPaused {
		return nil, fmt.Errorf("sandbox %q cannot be resumed from status %q (must be paused)", v.Name, v.Status)
	}

	id := workerVMIdentifier(v)
	userCfg, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
	dir := st.Dir
	if dir == "" && v.DiskPath != "" {
		dir = filepath.Dir(v.DiskPath)
	}
	if dir == "" {
		if vmsDir := c.workerVMsDir(mgr); vmsDir != "" {
			dir = filepath.Join(vmsDir, id)
		}
	}
	meta := buildDriverMetadata(kind, userCfg, st, v.StartupScript)
	if v.SocketPath != "" {
		meta["qmp_sock"] = v.SocketPath
	}

	spec := cruntime.SandboxSpec{
		ID:         id,
		Name:       v.Name,
		Kind:       kind,
		VCPUs:      v.VCPUs,
		MemoryMB:   v.MemoryMB,
		DiskSizeMB: int64(v.DiskMB),
		RootfsPath: v.RootfsPath,
		RootDir:    dir,
		Metadata:   meta,
	}
	src := cruntime.SuspendDest{
		SnapshotPath: v.SnapshotPath,
		MemFilePath:  v.MemFilePath,
		Dir:          dir,
	}

	handle, err := svc.Resume(ctx, spec, src, c.buildDriverNetAttachment(v, kind, mgr))
	if err != nil {
		return nil, err
	}

	v.Status = db.StatusRunning
	v.DesiredRunning = true
	if handle.PID > 0 {
		v.PID = handle.PID
	}
	if handle.SocketPath != "" {
		v.SocketPath = handle.SocketPath
	}
	if handle.ConsolePath != "" {
		st.ConsolePath = handle.ConsolePath
		if kind == cruntime.KindQEMU {
			st.SerialSock = handle.ConsolePath
		}
	}
	if handle.VsockCID > 0 {
		st.VsockCID = handle.VsockCID
	}
	v.RuntimeConfigJSON = mergeRuntimeConfigJSON(userCfg, st)
	v.UpdatedAt = time.Now().UTC()
	if store := mgr.GetStore(); store != nil {
		if err := store.SaveVM(ctx, v); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (c *Client) execVMOrDriver(ctx context.Context, mgr *vm.Manager, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	if isDriverManagedVM(v) {
		return c.execDriverSandbox(ctx, mgr, c.getSandboxService(), v, req, stdin)
	}
	if stdin != nil {
		return mgr.ExecVMInput(ctx, v.ID, req, stdin)
	}
	return mgr.ExecVM(ctx, v.ID, req)
}

func sanitizeMigrationTag(id string) string {
	s := strings.ToLower(strings.TrimSpace(id))
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "sandbox"
	}
	return out
}

func (c *Client) driverMigrationDir(mgr *vm.Manager, v *db.VM, vmKey string) (string, error) {
	if v != nil {
		_, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
		if strings.TrimSpace(st.Dir) != "" {
			return st.Dir, nil
		}
		if strings.TrimSpace(v.DiskPath) != "" {
			return filepath.Dir(v.DiskPath), nil
		}
	}
	vmsDir := c.workerVMsDir(mgr)
	if vmsDir == "" {
		return "", fmt.Errorf("worker VMs directory not configured")
	}
	return filepath.Join(vmsDir, vmKey), nil
}

func (c *Client) driverMigrationArtifactPath(mgr *vm.Manager, v *db.VM, kind cruntime.Kind, vmKey string) (string, error) {
	dir, err := c.driverMigrationDir(mgr, v, vmKey)
	if err != nil {
		return "", err
	}
	switch kind {
	case cruntime.KindQEMU:
		migPath := filepath.Join(dir, "migration.qcow2")
		if fi, statErr := os.Stat(migPath); statErr == nil && !fi.IsDir() {
			return migPath, nil
		}
		if v != nil && strings.TrimSpace(v.DiskPath) != "" {
			return v.DiskPath, nil
		}
		return filepath.Join(dir, "disk.qcow2"), nil
	case cruntime.KindPodman:
		return filepath.Join(dir, "migration-container.tar"), nil
	default:
		return "", fmt.Errorf("unsupported driver migration runtime %q", kind)
	}
}

func (c *Client) findComputeAgentForMigration() string {
	var candidates []string
	if strings.TrimSpace(c.Config.HomeDir) != "" {
		candidates = append(candidates, filepath.Join(strings.TrimSpace(c.Config.HomeDir), "bin", "compute-agent"))
	}
	candidates = append(candidates, "/usr/local/bin/compute-agent", "/usr/bin/compute-agent")
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), "compute-agent")}, candidates...)
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	return ""
}

// scanDriverMigrationArtifact prepares and scans the exportable migration artifact
// for a stopped QEMU VM (flattened standalone qcow2) or Podman container (committed
// docker-archive tarball).
func (c *Client) scanDriverMigrationArtifact(ctx context.Context, mgr *vm.Manager, svc *sandbox.Service, v *db.VM, chunkSize int, includeHashes bool) (*api.WorkerVMArtifactMapResponse, error) {
	if v == nil {
		return nil, fmt.Errorf("sandbox not found")
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	vmKey := workerVMIdentifier(v)
	dir, err := c.driverMigrationDir(mgr, v, vmKey)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create migration dir %s: %w", dir, err)
	}

	switch kind {
	case cruntime.KindQEMU:
		srcDisk := strings.TrimSpace(v.DiskPath)
		if srcDisk == "" {
			srcDisk = strings.TrimSpace(v.RootfsPath)
		}
		if srcDisk == "" {
			srcDisk = filepath.Join(dir, "disk.qcow2")
		}
		artifactPath := srcDisk
		// Flatten qcow2 overlay into a self-contained qcow2 so the target worker
		// does not depend on identical backing-file paths.
		if qemuImg, lpErr := exec.LookPath("qemu-img"); lpErr == nil {
			migPath := filepath.Join(dir, "migration.qcow2")
			_ = os.Remove(migPath)
			cmd := exec.CommandContext(ctx, qemuImg, "convert", "-O", "qcow2", srcDisk, migPath)
			if out, convErr := cmd.CombinedOutput(); convErr == nil {
				artifactPath = migPath
			} else {
				_ = os.Remove(migPath)
				log.Printf("[worker] qemu-img convert fallback to raw disk for %s: %v (%s)", vmKey, convErr, strings.TrimSpace(string(out)))
			}
		}
		return vm.ScanFileDataChunks(artifactPath, chunkSize, includeHashes)

	case cruntime.KindPodman:
		if svc == nil {
			return nil, fmt.Errorf("worker sandbox service not initialized")
		}
		tarPath := filepath.Join(dir, "migration-container.tar")
		_ = os.Remove(tarPath)
		inst := c.buildDriverSandboxInstance(v, kind, mgr)
		imgTag := fmt.Sprintf("localhost/compute-migrate/%s:latest", sanitizeMigrationTag(vmKey))
		if _, err := svc.ExportTemplate(ctx, inst, cruntime.ExportDest{
			OutputPath: tarPath,
			Name:       imgTag,
			Format:     "docker-archive",
		}); err != nil {
			return nil, fmt.Errorf("export podman container %s for migration: %w", vmKey, err)
		}
		return vm.ScanFileDataChunks(tarPath, chunkSize, includeHashes)

	default:
		return nil, fmt.Errorf("unsupported driver migration runtime %q", kind)
	}
}

func (c *Client) exportDriverMigrationChunk(ctx context.Context, mgr *vm.Manager, v *db.VM, offset int64, length int) (*api.WorkerVMExportDiskResponse, error) {
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	vmKey := workerVMIdentifier(v)
	artifactPath, err := c.driverMigrationArtifactPath(mgr, v, kind, vmKey)
	if err != nil {
		return nil, err
	}
	return vm.ExportFileChunk(artifactPath, offset, length)
}

func (c *Client) detectIncomingDriverMigrationKind(ctx context.Context, mgr *vm.Manager, payload api.WorkerVMImportDiskRequest) (cruntime.Kind, *db.VM, bool) {
	var incoming *db.VM
	if len(payload.VM) > 0 {
		var parsed db.VM
		if err := json.Unmarshal(payload.VM, &parsed); err == nil {
			incoming = &parsed
			if kind, err := cruntime.NormalizeKind(parsed.Runtime); err == nil && isDriverManagedRuntimeKind(kind) {
				return kind, incoming, true
			}
		}
	}
	if existing, err := mgr.GetVM(ctx, payload.VMID); err == nil && existing != nil && isDriverManagedVM(existing) {
		if kind, err := cruntime.NormalizeKind(existing.Runtime); err == nil {
			return kind, incoming, true
		}
	}
	vmsDir := c.workerVMsDir(mgr)
	if vmsDir != "" && strings.TrimSpace(payload.VMID) != "" {
		dir := filepath.Join(vmsDir, payload.VMID)
		if fi, err := os.Stat(filepath.Join(dir, "migration-container.tar")); err == nil && !fi.IsDir() {
			return cruntime.KindPodman, incoming, true
		}
		if fi, err := os.Stat(filepath.Join(dir, "disk.qcow2")); err == nil && !fi.IsDir() {
			return cruntime.KindQEMU, incoming, true
		}
	}
	return "", incoming, false
}

func parsePodmanLoadedImage(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		const prefix = "Loaded image:"
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func (c *Client) importDriverMigrationChunk(ctx context.Context, mgr *vm.Manager, kind cruntime.Kind, incoming *db.VM, payload api.WorkerVMImportDiskRequest) (*db.VM, error) {
	vmKey := strings.TrimSpace(payload.VMID)
	if incoming != nil && strings.TrimSpace(incoming.InternalID) != "" {
		vmKey = strings.TrimSpace(incoming.InternalID)
	}
	if vmKey == "" || strings.Contains(vmKey, "..") || strings.ContainsAny(vmKey, "/\\") {
		return nil, fmt.Errorf("invalid vm_id %q", payload.VMID)
	}
	vmsDir := c.workerVMsDir(mgr)
	if vmsDir == "" {
		return nil, fmt.Errorf("worker VMs directory not configured")
	}
	dir := filepath.Join(vmsDir, vmKey)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create target sandbox dir %s: %w", dir, err)
	}

	var targetPath string
	switch kind {
	case cruntime.KindQEMU:
		targetPath = filepath.Join(dir, "disk.qcow2")
	case cruntime.KindPodman:
		targetPath = filepath.Join(dir, "migration-container.tar")
	default:
		return nil, fmt.Errorf("unsupported driver migration runtime %q", kind)
	}

	truncate := payload.Init || (payload.Offset == 0 && !payload.NoTruncate)
	resize := payload.Resize
	if truncate || resize || payload.WriteZero || payload.Data != "" {
		if err := vm.ImportFileChunkWithSHA256(
			targetPath,
			payload.Offset,
			payload.TotalSize,
			payload.Data,
			payload.Gzipped,
			truncate,
			resize,
			payload.WriteZero,
			payload.RawLength,
			payload.SHA256,
		); err != nil {
			return nil, err
		}
	}

	if !payload.Finalize {
		existing, _ := mgr.GetVM(ctx, vmKey)
		return existing, nil
	}

	if incoming == nil {
		return nil, fmt.Errorf("vm metadata is required when finalizing %s migration", kind)
	}
	st := mgr.GetStore()
	if st == nil {
		return nil, fmt.Errorf("worker store not available")
	}

	rec := *incoming
	if rec.InternalID == "" {
		rec.InternalID = vmKey
	}
	if rec.ID == "" {
		rec.ID = rec.Name
	}
	if rec.ID == "" {
		rec.ID = vmKey
	}
	rec.Runtime = string(kind)
	rec.Status = db.StatusStopped
	rec.DesiredRunning = false
	rec.WorkerID = "nod_host_local"
	rec.PID = 0
	rec.SnapshotPath = ""
	rec.MemFilePath = ""
	rec.AutoHibernated = false
	rec.HibernateReason = ""
	rec.ClearPendingMigration()

	// Allocate a fresh IP and MAC on this worker's subnet.
	if netMgr := mgr.GetNetworkManager(); netMgr != nil {
		usedIPs, err := st.GetAllocatedIPs(ctx)
		if err != nil {
			return nil, fmt.Errorf("fetch used IPs: %w", err)
		}
		if gw := netMgr.GetGatewayIP(); gw != "" {
			usedIPs[gw] = true
		}
		if bIP, _, err := net.ParseCIDR(netMgr.GetConfig().BridgeIP); err == nil {
			usedIPs[bIP.String()] = true
		}
		ip, mac, err := netMgr.AllocateIP(usedIPs)
		if err != nil {
			return nil, fmt.Errorf("allocate IP on target worker: %w", err)
		}
		rec.IPAddress = ip
		rec.MACAddress = mac
		if rec.PublicIPEnabled {
			rec.PublicIP = ip
		} else {
			rec.PublicIP = ""
		}
	}

	userCfg, drState := splitRuntimeConfigJSON(rec.RuntimeConfigJSON)
	allAuthKeys := collectDriverAuthorizedKeys(rec.SSHPublicKey, append(append([]string(nil), drState.AuthorizedSSHKeys...), payload.AuthorizedSSHKeys...), c.workerSSHKeyPath(mgr))
	drState.Dir = dir
	drState.AuthorizedSSHKeys = allAuthKeys

	switch kind {
	case cruntime.KindQEMU:
		cleanID := strings.ReplaceAll(strings.TrimPrefix(vmKey, "ins_"), "-", "")
		if len(cleanID) > 8 {
			cleanID = cleanID[:8]
		}
		if cleanID == "" {
			cleanID = strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
		}
		rec.TAPDevice = fmt.Sprintf("cmptap-%s", cleanID)
		rec.DiskPath = targetPath
		rec.RootfsPath = targetPath
		rec.SocketPath = filepath.Join(dir, "qmp.sock")
		drState.SerialSock = filepath.Join(dir, "serial.sock")
		drState.ConsolePath = drState.SerialSock
		drState.VsockCID = 0

		// Regenerate cidata.iso with a new instance-id so cloud-init applies
		// the target worker's static IP, gateway, MAC, SSH keys, and compute-agent.
		seedPath := filepath.Join(dir, "cidata.iso")
		netAtt := c.buildDriverNetAttachment(&rec, kind, mgr)
		ciCfg := qemuruntime.CloudInitConfig{
			InstanceID:      fmt.Sprintf("%s-mig-%d", vmKey, time.Now().Unix()),
			Hostname:        rec.Name,
			SSHPublicKey:    strings.Join(allAuthKeys, "\n"),
			StartupScript:   rec.StartupScript,
			AgentBinaryPath: c.findComputeAgentForMigration(),
		}
		if netAtt != nil {
			if netAtt.CIDR != "" {
				ciCfg.StaticIP = netAtt.CIDR
			} else {
				ciCfg.StaticIP = netAtt.IP
			}
			ciCfg.Gateway = netAtt.Gateway
			ciCfg.DNSServers = netAtt.DNSServers
			ciCfg.MAC = netAtt.MAC
		}
		if err := qemuruntime.GenerateSeedISO(seedPath, ciCfg); err != nil {
			return nil, fmt.Errorf("generate target cidata.iso: %w", err)
		}
		drState.ConfigPath = seedPath

	case cruntime.KindPodman:
		loadCmd := exec.CommandContext(ctx, "podman", "load", "-i", targetPath)
		out, loadErr := loadCmd.CombinedOutput()
		_ = os.Remove(targetPath)
		if loadErr != nil {
			return nil, fmt.Errorf("podman load migrated archive: %w (%s)", loadErr, strings.TrimSpace(string(out)))
		}
		loadedImg := parsePodmanLoadedImage(string(out))
		if loadedImg == "" {
			loadedImg = fmt.Sprintf("localhost/compute-migrate/%s:latest", sanitizeMigrationTag(vmKey))
		}
		rec.TAPDevice = podmanruntime.HostVethName(vmKey)
		rec.RootfsPath = loadedImg
		rec.DiskPath = ""
		rec.SocketPath = ""
		drState.Image = loadedImg
		drState.RuntimeID = podmanruntime.ContainerName(vmKey)
		drState.ConsolePath = drState.RuntimeID
	}

	rec.RuntimeConfigJSON = mergeRuntimeConfigJSON(userCfg, drState)
	rec.UpdatedAt = time.Now().UTC()
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = rec.UpdatedAt
	}
	if err := st.SaveVM(ctx, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}
