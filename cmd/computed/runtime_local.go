package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Rashid2G/compute/internal/config"
	"github.com/Rashid2G/compute/internal/db"
	"github.com/Rashid2G/compute/internal/dns"
	"github.com/Rashid2G/compute/internal/network"
	nodenet "github.com/Rashid2G/compute/internal/node/network"
	cruntime "github.com/Rashid2G/compute/internal/runtime"
	podmanruntime "github.com/Rashid2G/compute/internal/runtime/podman"
	"github.com/Rashid2G/compute/internal/vm"
	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"
)

const driverStateMetaKey = "_compute_runtime"

type driverRuntimeState struct {
	Image       string `json:"image,omitempty"`
	Dir         string `json:"dir,omitempty"`
	RuntimeID   string `json:"runtime_id,omitempty"`
	ConsolePath string `json:"console_path,omitempty"`
	SerialSock  string `json:"serial_sock,omitempty"`
	ConfigPath  string `json:"config_path,omitempty"`
	BaseRootfs  string `json:"base_rootfs,omitempty"`
	VsockCID    uint32 `json:"vsock_cid,omitempty"`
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

func (s *Server) buildDriverSandboxInstance(v *db.VM, kind cruntime.Kind) *cruntime.SandboxInstance {
	id := vmIdentifier(v)
	userCfg, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
	dir := st.Dir
	if dir == "" && v.DiskPath != "" {
		dir = filepath.Dir(v.DiskPath)
	}
	if dir == "" && s.cfg.Images.VMsDir != "" {
		dir = filepath.Join(s.cfg.Images.VMsDir, id)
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
		inst.Net = s.buildDriverNetAttachment(v, kind)
	}
	return inst
}

func (s *Server) buildDriverNetAttachment(v *db.VM, kind cruntime.Kind) *cruntime.NetAttachment {
	netCfg := s.networkConfig()
	bridgeName := netCfg.BridgeName
	gateway := netCfg.GatewayIP
	if gateway == "" && s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil {
		gateway = s.vmMgr.GetNetworkManager().GetGatewayIP()
	}
	subnetCIDR := netCfg.SubnetCIDR
	var dnsServers []string

	if v != nil && strings.TrimSpace(v.NetworkID) != "" && s.ipamCtrl != nil {
		if netRec, err := s.ipamCtrl.GetNetwork(context.Background(), "", strings.TrimSpace(v.NetworkID)); err == nil && netRec != nil {
			bridgeName = nodenet.BridgeName(uint32(netRec.VNI))
			gateway = netRec.GatewayIP
			subnetCIDR = netRec.CIDR
			if netRec.DNSEnabled && gateway != "" && net.ParseIP(gateway) != nil {
				dnsServers = append(dnsServers, gateway)
			}
			if netRec.EgressMode != "none" {
				dnsServers = append(dnsServers, "1.1.1.1", "8.8.8.8")
			}
		}
	}

	cidr := ""
	if v.IPAddress != "" && v.IPAddress != "dhcp" {
		prefixLen := 24
		if _, subnet, err := net.ParseCIDR(subnetCIDR); err == nil && subnet != nil {
			ones, _ := subnet.Mask.Size()
			if ones > 0 {
				prefixLen = ones
			}
		}
		cidr = fmt.Sprintf("%s/%d", v.IPAddress, prefixLen)
	}
	if len(dnsServers) == 0 {
		if s.cfg.DNS.Enabled && gateway != "" && net.ParseIP(gateway) != nil {
			dnsServers = append(dnsServers, gateway)
		}
		dnsServers = append(dnsServers, "1.1.1.1", "8.8.8.8")
	}

	att := &cruntime.NetAttachment{
		BridgeName: bridgeName,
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

func (s *Server) resolveQEMUImagePath(ctx context.Context, req vm.CreateRequest, normalizedImage string) (string, error) {
	if req.Template != "" {
		if tpl, err := s.getTemplateRecord(ctx, req.Template); err == nil && tpl != nil && tpl.DiskPath != "" {
			if _, statErr := os.Stat(tpl.DiskPath); statErr == nil {
				return tpl.DiskPath, nil
			}
		}
	}
	if imgRec, err := s.getImageRecord(ctx, normalizedImage); err == nil && imgRec != nil && imgRec.RootfsPath != "" {
		if _, statErr := os.Stat(imgRec.RootfsPath); statErr == nil {
			return imgRec.RootfsPath, nil
		}
	}
	if tplRec, err := s.getTemplateRecord(ctx, normalizedImage); err == nil && tplRec != nil && tplRec.DiskPath != "" {
		if _, statErr := os.Stat(tplRec.DiskPath); statErr == nil {
			return tplRec.DiskPath, nil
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
	if s.vmMgr != nil && s.vmMgr.GetStorageManager() != nil {
		scfg := s.vmMgr.GetStorageManager().GetConfig()
		if scfg.BaseImagesDir != "" {
			searchDirs = append(searchDirs, scfg.BaseImagesDir)
		}
		if scfg.TemplatesDir != "" {
			searchDirs = append(searchDirs, scfg.TemplatesDir)
		}
	} else if s.cfg.Images.ImagesDir != "" {
		searchDirs = append(searchDirs, s.cfg.Images.ImagesDir)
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
		for _, c := range candidates {
			full := filepath.Join(dir, c)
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
			return "", &httpStatusError{
				code: http.StatusBadRequest,
				err:  fmt.Errorf("qemu iso_path %q not accessible: %w", iso, err),
			}
		}
		if fi.IsDir() {
			return "", &httpStatusError{
				code: http.StatusBadRequest,
				err:  fmt.Errorf("qemu iso_path %q is a directory, expected an ISO file", iso),
			}
		}
		return "", nil
	}

	baseDir := s.cfg.Images.ImagesDir
	if len(searchDirs) > 0 {
		baseDir = searchDirs[0]
	}
	return "", &httpStatusError{
		code: http.StatusNotFound,
		err:  fmt.Errorf("qemu image %q not found in %s (download a cloud image e.g. `curl -fSL -o %s/ubuntu-24.04-cloudimg.img https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img` or pass runtime_config.iso_path)", normalizedImage, baseDir, baseDir),
	}
}

func (s *Server) createLocalDriverSandbox(ctx context.Context, req vm.CreateRequest, kind cruntime.Kind) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("local runtime %q is unavailable: sandbox service not initialized", kind),
		}
	}

	st := s.getStore()
	if st == nil {
		return nil, fmt.Errorf("store not available")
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
			return nil, &httpStatusError{
				code: http.StatusBadRequest,
				err:  fmt.Errorf("invalid sandbox name %q: names must be lowercase letters, digits, and dashes (a DNS label, max %d chars)", name, dns.MaxLabelLength),
			}
		}
		if existing, _ := st.GetVMByOwner(ctx, ownerID, name); existing != nil {
			return nil, &httpStatusError{
				code: http.StatusConflict,
				err:  fmt.Errorf("a VM named %q already exists for owner %q", name, ownerID),
			}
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
			return nil, &httpStatusError{
				code: http.StatusBadRequest,
				err:  fmt.Errorf("invalid tier '%s': supported tiers are '1vcpu', '2vcpu', or '4vcpu'", req.Tier),
			}
		}
	}

	diskMB := req.DiskMB
	if diskMB <= 0 && req.DiskGB > 0 {
		diskMB = req.DiskGB * 1024
	}
	vcpus, memoryMB, diskMB, specErr := config.ValidateAndNormalizeSpecsForRuntime(string(kind), req.VCPUs, req.MemoryMB, diskMB)
	if specErr != nil {
		return nil, &httpStatusError{code: http.StatusBadRequest, err: specErr}
	}

	normalizedImage, imgErr := config.ValidateImageForRuntime(string(kind), req.Image)
	if imgErr != nil {
		return nil, &httpStatusError{code: http.StatusBadRequest, err: imgErr}
	}

	var qemuBasePath string
	var qemuCloneDisk string
	if kind == cruntime.KindQEMU {
		if cloneDisk, ok := req.RuntimeConfig["clone_from_disk"].(string); ok && strings.TrimSpace(cloneDisk) != "" {
			qemuCloneDisk = filepath.Clean(strings.TrimSpace(cloneDisk))
		} else {
			var rErr error
			qemuBasePath, rErr = s.resolveQEMUImagePath(ctx, req, normalizedImage)
			if rErr != nil {
				return nil, rErr
			}
		}
	}

	// Resolve SSH public key if provided or configured by ID.
	var embeddedPubKey, embeddedKeyName string
	if strings.TrimSpace(req.SSHPublicKey) != "" {
		embeddedPubKey = strings.TrimSpace(req.SSHPublicKey)
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(embeddedPubKey)); err != nil {
			return nil, &httpStatusError{code: http.StatusBadRequest, err: fmt.Errorf("invalid ssh_public_key: %w", err)}
		}
		embeddedKeyName = "custom"
	} else if strings.TrimSpace(req.SSHKeyID) != "" {
		if key, err := st.GetSSHKeyByOwner(ctx, ownerID, req.SSHKeyID); err == nil && key != nil {
			embeddedPubKey = key.PublicKey
			embeddedKeyName = key.Name
		} else if key, err := st.GetSSHKey(ctx, req.SSHKeyID); err == nil && key != nil && (req.AllowCrossOwner || key.OwnerID == ownerID) {
			embeddedPubKey = key.PublicKey
			embeddedKeyName = key.Name
		} else {
			return nil, &httpStatusError{code: http.StatusNotFound, err: fmt.Errorf("ssh key not found: %s", req.SSHKeyID)}
		}
	}

	// Allocate local bridge IP and MAC (may be overridden by named network IPAM in executeCreateVM).
	var ip, mac string
	if s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil {
		netMgr := s.vmMgr.GetNetworkManager()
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
				return nil, &httpStatusError{code: http.StatusBadRequest, err: fmt.Errorf("invalid requested IP: %w", err)}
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
			return nil, &httpStatusError{code: http.StatusBadRequest, err: fmt.Errorf("invalid network_isolation %q", req.NetworkIsolation)}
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
	if s.cfg.Images.VMsDir != "" {
		sandboxDir = filepath.Join(s.cfg.Images.VMsDir, internalID)
	}

	// For QEMU sandboxes, also include the daemon's internal SSH public key so
	// `compute ssh` and SSH-backed guest operations work without requiring a user key.
	sshPubKey := embeddedPubKey
	if kind == cruntime.KindQEMU && strings.TrimSpace(s.cfg.Images.SSHKeyPath) != "" {
		if pubBytes, err := os.ReadFile(s.cfg.Images.SSHKeyPath + ".pub"); err == nil {
			internalPub := strings.TrimSpace(string(pubBytes))
			if internalPub != "" {
				if sshPubKey == "" {
					sshPubKey = internalPub
				} else if !strings.Contains(sshPubKey, internalPub) {
					sshPubKey = sshPubKey + "\n" + internalPub
				}
			}
		}
	}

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
		Net:          s.buildDriverNetAttachment(tmpVM, kind),
		Metadata:     meta,
	}

	prep, err := s.sandboxSvc.Prepare(ctx, spec)
	if err != nil {
		if errors.Is(err, cruntime.ErrInvalidSpec) {
			return nil, &httpStatusError{code: http.StatusBadRequest, err: err}
		}
		if errors.Is(err, cruntime.ErrNotFound) {
			return nil, &httpStatusError{code: http.StatusNotFound, err: err}
		}
		if errors.Is(err, cruntime.ErrRuntimeUnavailable) {
			return nil, &httpStatusError{code: http.StatusServiceUnavailable, err: err}
		}
		return nil, err
	}

	var tapDev, socketPath, rootfsPath, diskPath string
	drState := driverRuntimeState{
		Image: normalizedImage,
		Dir:   prep.Dir,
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
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		workerID = "nod_host_local"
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
		WorkerID:          workerID,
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

	if req.QuotaLimits != nil {
		if err := st.CreateVMWithQuotaCheck(ctx, rec, *req.QuotaLimits); err != nil {
			_ = s.sandboxSvc.Delete(context.WithoutCancel(ctx), s.buildDriverSandboxInstance(rec, kind))
			return nil, err
		}
	} else if err := s.saveVMRecord(ctx, rec); err != nil {
		_ = s.sandboxSvc.Delete(context.WithoutCancel(ctx), s.buildDriverSandboxInstance(rec, kind))
		return nil, err
	}

	return rec, nil
}

func (s *Server) startLocalDriverSandbox(ctx context.Context, v *db.VM) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}

	id := vmIdentifier(v)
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
	if dir == "" && s.cfg.Images.VMsDir != "" {
		dir = filepath.Join(s.cfg.Images.VMsDir, id)
	}

	var netAttach *cruntime.NetAttachment
	var netMgr *network.Manager
	if s.vmMgr != nil {
		netMgr = s.vmMgr.GetNetworkManager()
	}
	if netMgr != nil {
		var managedBridge string
		if strings.TrimSpace(v.NetworkID) != "" && s.ipamCtrl != nil {
			if netRec, nErr := s.ipamCtrl.GetNetwork(ctx, "", strings.TrimSpace(v.NetworkID)); nErr == nil && netRec != nil {
				br, mErr := netMgr.EnsureManagedNetwork(ctx, network.ManagedNetwork{
					ID:         netRec.ID,
					Name:       netRec.Name,
					VNI:        uint32(netRec.VNI),
					BridgeName: nodenet.BridgeName(uint32(netRec.VNI)),
					CIDR:       netRec.CIDR,
					GatewayIP:  netRec.GatewayIP,
					EgressMode: netRec.EgressMode,
					DNSEnabled: netRec.DNSEnabled,
				})
				if mErr != nil {
					return nil, fmt.Errorf("ensure managed network %s: %w", netRec.Name, mErr)
				}
				managedBridge = br
			}
		}
		if managedBridge != "" {
			netAttach = s.buildDriverNetAttachment(v, kind)
			if kind == cruntime.KindQEMU && v.TAPDevice != "" {
				curInst := s.buildDriverSandboxInstance(v, kind)
				if curState, sErr := s.sandboxSvc.Status(ctx, curInst); sErr != nil || (!curState.Running && !curState.Paused) {
					_ = netMgr.RemoveTAP(ctx, v.TAPDevice)
				}
				if err := netMgr.SetupTAPOnBridge(ctx, v.TAPDevice, managedBridge); err != nil {
					return nil, fmt.Errorf("setup TAP %s on %s for QEMU sandbox: %w", v.TAPDevice, managedBridge, err)
				}
			}
		} else if err := netMgr.EnsureNetwork(ctx); err == nil {
			netAttach = s.buildDriverNetAttachment(v, kind)
			if kind == cruntime.KindQEMU && v.TAPDevice != "" {
				curInst := s.buildDriverSandboxInstance(v, kind)
				if curState, sErr := s.sandboxSvc.Status(ctx, curInst); sErr != nil || (!curState.Running && !curState.Paused) {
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
			if candidate := filepath.Join(dir, "cidata.iso"); regularFileExists(candidate) {
				prep.ConfigPath = candidate
			}
		}
	}

	handle, err := s.sandboxSvc.Start(ctx, prep, netAttach)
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
	v.RuntimeConfigJSON = mergeRuntimeConfigJSON(userCfg, st)
	v.UpdatedAt = time.Now().UTC()
	if err := s.saveVMRecord(ctx, v); err != nil {
		return nil, err
	}
	if kind == cruntime.KindPodman {
		keys := s.resolvedVMAuthorizedSSHKeys(ctx, v)
		if len(keys) > 0 {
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
if [ -x /usr/sbin/sshd ]; then
  mkdir -p /run/sshd /etc/ssh/sshd_config.d
  [ -f /etc/ssh/ssh_host_ed25519_key ] || ssh-keygen -A >/dev/null 2>&1 || true
  if [ ! -f /etc/ssh/sshd_config.d/compute.conf ]; then
    printf 'PubkeyAuthentication yes\nPermitRootLogin prohibit-password\nUsePAM no\n' > /etc/ssh/sshd_config.d/compute.conf
  fi
  pgrep -x sshd >/dev/null 2>&1 || /usr/sbin/sshd
fi`
			syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, _ = s.execLocalDriverSandbox(syncCtx, v, vm.ExecRequest{Command: script, Timeout: 15}, strings.NewReader(payload))
			cancel()
		}
	}
	return v, nil
}

func (s *Server) stopLocalDriverSandbox(ctx context.Context, v *db.VM) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	inst := s.buildDriverSandboxInstance(v, kind)
	if err := s.sandboxSvc.Stop(ctx, inst, 10*time.Second); err != nil && !errors.Is(err, cruntime.ErrNotFound) {
		return nil, err
	}
	if kind == cruntime.KindQEMU && s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil && v.TAPDevice != "" {
		_ = s.vmMgr.GetNetworkManager().RemoveTAP(ctx, v.TAPDevice)
	}
	v.Status = db.StatusStopped
	v.DesiredRunning = false
	v.PID = 0
	v.UpdatedAt = time.Now().UTC()
	if err := s.saveVMRecord(ctx, v); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Server) deleteLocalDriverSandbox(ctx context.Context, v *db.VM) error {
	if s.sandboxSvc == nil {
		return &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return err
	}
	inst := s.buildDriverSandboxInstance(v, kind)
	if err := s.sandboxSvc.Delete(ctx, inst); err != nil && !errors.Is(err, cruntime.ErrNotFound) {
		return err
	}
	if kind == cruntime.KindQEMU && s.vmMgr != nil && s.vmMgr.GetNetworkManager() != nil && v.TAPDevice != "" {
		_ = s.vmMgr.GetNetworkManager().RemoveTAP(ctx, v.TAPDevice)
	}
	if inst.Dir != "" && s.cfg.Images.VMsDir != "" {
		cleanBase := filepath.Clean(s.cfg.Images.VMsDir)
		cleanDir := filepath.Clean(inst.Dir)
		if strings.HasPrefix(cleanDir, cleanBase+string(filepath.Separator)) {
			_ = os.RemoveAll(cleanDir)
		}
	}
	return s.deleteVMRecord(ctx, vmIdentifier(v))
}

func (s *Server) cloneLocalDriverSandbox(ctx context.Context, src *db.VM, req vm.CreateRequest) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	if src == nil {
		return nil, &httpStatusError{code: http.StatusNotFound, err: errors.New("clone source not found")}
	}
	kind, err := cruntime.NormalizeKind(src.Runtime)
	if err != nil {
		return nil, err
	}
	if kind != cruntime.KindQEMU {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("%w: cloning/replication is not supported for %s sandboxes", cruntime.ErrUnsupported, kind),
		}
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
		return nil, &httpStatusError{
			code: http.StatusBadRequest,
			err:  fmt.Errorf("clone source QEMU sandbox %q has no disk image", src.Name),
		}
	}
	if _, statErr := os.Stat(srcDisk); statErr != nil {
		return nil, &httpStatusError{
			code: http.StatusBadRequest,
			err:  fmt.Errorf("clone source QEMU disk %q not accessible: %w", srcDisk, statErr),
		}
	}

	// Best-effort filesystem flush inside a running guest before cloning disk.
	if src.Status == db.StatusRunning {
		syncCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, _ = s.execLocalDriverSandbox(syncCtx, src, vm.ExecRequest{Command: "sync", Timeout: 8}, nil)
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
	if strings.TrimSpace(req.WorkerID) == "" {
		req.WorkerID = src.WorkerID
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

	return s.createLocalDriverSandbox(ctx, req, kind)
}

func (s *Server) suspendLocalDriverSandbox(ctx context.Context, v *db.VM) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if caps := s.sandboxSvc.ProbeCapabilities(ctx); !caps[kind].SupportsSuspend {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("%w: pause/suspend is not supported for %s sandboxes", cruntime.ErrUnsupported, kind),
		}
	}
	if v.Status != db.StatusRunning {
		return nil, &httpStatusError{
			code: http.StatusConflict,
			err:  fmt.Errorf("sandbox %q cannot be paused from status %q (must be running)", v.Name, v.Status),
		}
	}

	inst := s.buildDriverSandboxInstance(v, kind)
	res, err := s.sandboxSvc.Suspend(ctx, inst, cruntime.SuspendDest{Dir: inst.Dir})
	if err != nil {
		if errors.Is(err, cruntime.ErrUnsupported) {
			return nil, &httpStatusError{
				code: http.StatusNotImplemented,
				err:  fmt.Errorf("%w: pause/suspend is not supported for %s sandboxes", cruntime.ErrUnsupported, kind),
			}
		}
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
	if err := s.saveVMRecord(ctx, v); err != nil {
		return nil, err
	}
	return v, nil
}

func (s *Server) resumeLocalDriverSandbox(ctx context.Context, v *db.VM) (*db.VM, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if caps := s.sandboxSvc.ProbeCapabilities(ctx); !caps[kind].SupportsSuspend {
		return nil, &httpStatusError{
			code: http.StatusNotImplemented,
			err:  fmt.Errorf("%w: resume is not supported for %s sandboxes", cruntime.ErrUnsupported, kind),
		}
	}
	if v.Status != db.StatusPaused {
		return nil, &httpStatusError{
			code: http.StatusConflict,
			err:  fmt.Errorf("sandbox %q cannot be resumed from status %q (must be paused)", v.Name, v.Status),
		}
	}

	id := vmIdentifier(v)
	userCfg, st := splitRuntimeConfigJSON(v.RuntimeConfigJSON)
	dir := st.Dir
	if dir == "" && v.DiskPath != "" {
		dir = filepath.Dir(v.DiskPath)
	}
	if dir == "" && s.cfg.Images.VMsDir != "" {
		dir = filepath.Join(s.cfg.Images.VMsDir, id)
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

	handle, err := s.sandboxSvc.Resume(ctx, spec, src, s.buildDriverNetAttachment(v, kind))
	if err != nil {
		if errors.Is(err, cruntime.ErrUnsupported) {
			return nil, &httpStatusError{
				code: http.StatusNotImplemented,
				err:  fmt.Errorf("%w: resume is not supported for %s sandboxes", cruntime.ErrUnsupported, kind),
			}
		}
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
	if err := s.saveVMRecord(ctx, v); err != nil {
		return nil, err
	}
	if kind == cruntime.KindPodman {
		keys := s.resolvedVMAuthorizedSSHKeys(ctx, v)
		if len(keys) > 0 {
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
if [ -x /usr/sbin/sshd ]; then
  mkdir -p /run/sshd /etc/ssh/sshd_config.d
  [ -f /etc/ssh/ssh_host_ed25519_key ] || ssh-keygen -A >/dev/null 2>&1 || true
  if [ ! -f /etc/ssh/sshd_config.d/compute.conf ]; then
    printf 'PubkeyAuthentication yes\nPermitRootLogin prohibit-password\nUsePAM no\n' > /etc/ssh/sshd_config.d/compute.conf
  fi
  pgrep -x sshd >/dev/null 2>&1 || /usr/sbin/sshd
fi`
			syncCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, _ = s.execLocalDriverSandbox(syncCtx, v, vm.ExecRequest{Command: script, Timeout: 15}, strings.NewReader(payload))
			cancel()
		}
	}
	return v, nil
}

func (s *Server) execLocalDriverSandbox(ctx context.Context, v *db.VM, req vm.ExecRequest, stdin io.Reader) (*vm.ExecResponse, error) {
	if s.sandboxSvc == nil {
		return nil, &httpStatusError{code: http.StatusNotImplemented, err: errors.New("sandbox service not initialized")}
	}
	kind, err := cruntime.NormalizeKind(v.Runtime)
	if err != nil {
		return nil, err
	}
	if !v.Status.IsActiveRunning() {
		return nil, &httpStatusError{code: http.StatusConflict, err: fmt.Errorf("sandbox %s is not running (status: %s)", v.Name, v.Status)}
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

	inst := s.buildDriverSandboxInstance(v, kind)
	rtReq := cruntime.ExecRequest{
		Command: []string{"/bin/sh", "-c", req.Command},
		User:    strings.TrimSpace(req.User),
		Env:     req.Env,
		WorkDir: req.WorkDir,
		Stdin:   stdinBytes,
		Timeout: timeout,
	}

	res, err := s.sandboxSvc.Exec(ctx, inst, rtReq)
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

func regularFileExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

func findComputeAgentBinary() string {
	candidates := []string{
		"/usr/local/bin/compute-agent",
		"/usr/bin/compute-agent",
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append([]string{filepath.Join(filepath.Dir(exe), "compute-agent")}, candidates...)
	}
	for _, p := range candidates {
		if regularFileExists(p) {
			return p
		}
	}
	return ""
}
