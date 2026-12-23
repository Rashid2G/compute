package qemu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	isoSectorSize    = 2048
	isoVolumeLabel   = "CIDATA"
	isoSystemID      = "LINUX"
	isoPVDSector     = 16
	isoTermSector    = 17
	isoPathLSector   = 18
	isoPathMSector   = 19
	isoRootDirSector = 20

	// POSIX file mode bits for Rock Ridge PX entries.
	rrModeDir  uint32 = 0o040755
	rrModeFile uint32 = 0o100644
	rrModeExec uint32 = 0o100755
)

// CloudInitConfig holds the NoCloud seed metadata and optional offline agent bundle.
type CloudInitConfig struct {
	InstanceID      string
	Hostname        string
	Username        string
	SSHPublicKey    string
	SSHPublicKeys   []string
	StartupScript   string
	AgentBinaryPath string
	AgentPort       uint32
	StaticIP        string // IPv4/CIDR (e.g. "10.0.2.15/24") or bare IPv4 (defaults to /24)
	Gateway         string
	DNSServers      []string
	MAC             string
}

type isoFile struct {
	isoName string // Uppercase ISO9660 name with ";1"
	rrName  string // Exact POSIX name via Rock Ridge NM
	mode    uint32
	data    []byte
}

// GenerateSeedISO creates a pure-Go ISO9660 + Rock Ridge NoCloud seed ISO with
// volume label "CIDATA" at outPath containing meta-data, user-data, optional
// network-config, and optional bundled compute-agent binary.
func GenerateSeedISO(outPath string, cfg CloudInitConfig) error {
	if strings.TrimSpace(outPath) == "" {
		return errors.New("seed ISO output path is required")
	}

	instanceID := strings.TrimSpace(cfg.InstanceID)
	if instanceID == "" {
		return errors.New("cloud-init instance ID is required")
	}
	hostname := strings.TrimSpace(cfg.Hostname)
	if hostname == "" {
		hostname = instanceID
	}

	files := make([]isoFile, 0, 4)

	metaData := buildMetaDataYAML(instanceID, hostname)
	files = append(files, isoFile{
		isoName: "META_DAT.;1",
		rrName:  "meta-data",
		mode:    rrModeFile,
		data:    []byte(metaData),
	})

	var agentData []byte
	if strings.TrimSpace(cfg.AgentBinaryPath) != "" {
		var err error
		agentData, err = os.ReadFile(cfg.AgentBinaryPath)
		if err != nil {
			return fmt.Errorf("read compute-agent binary %q: %w", cfg.AgentBinaryPath, err)
		}
		files = append(files, isoFile{
			isoName: "COMPUTE_.AGT;1",
			rrName:  "compute-agent",
			mode:    rrModeExec,
			data:    agentData,
		})
	}

	userData := buildUserDataYAML(cfg, hostname, len(agentData) > 0)
	files = append(files, isoFile{
		isoName: "USER_DAT.;1",
		rrName:  "user-data",
		mode:    rrModeFile,
		data:    []byte(userData),
	})

	if strings.TrimSpace(cfg.StaticIP) != "" {
		netCfg, err := buildNetworkConfigYAML(cfg)
		if err != nil {
			return err
		}
		files = append(files, isoFile{
			isoName: "NETWORK_.CFG;1",
			rrName:  "network-config",
			mode:    rrModeFile,
			data:    []byte(netCfg),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].isoName < files[j].isoName
	})

	isoBytes, err := buildISO9660(isoVolumeLabel, files, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("build ISO9660 seed image: %w", err)
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return fmt.Errorf("create seed ISO directory: %w", err)
	}

	tmpPath := outPath + ".tmp"
	if err := os.WriteFile(tmpPath, isoBytes, 0o644); err != nil {
		return fmt.Errorf("write temp seed ISO %q: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("commit seed ISO %q: %w", outPath, err)
	}
	return nil
}

func buildMetaDataYAML(instanceID, hostname string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "instance-id: %s\n", yamlQuote(instanceID))
	fmt.Fprintf(&b, "local-hostname: %s\n", yamlQuote(hostname))
	return b.String()
}

func buildUserDataYAML(cfg CloudInitConfig, hostname string, hasAgent bool) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	fmt.Fprintf(&b, "hostname: %s\n", yamlQuote(hostname))
	b.WriteString("manage_etc_hosts: true\n")

	keys := collectSSHKeys(cfg.SSHPublicKey, cfg.SSHPublicKeys)
	username := strings.TrimSpace(cfg.Username)
	if username == "" {
		username = "compute"
	}
	b.WriteString("users:\n")
	b.WriteString("  - default\n")
	fmt.Fprintf(&b, "  - name: %s\n", yamlQuote(username))
	b.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
	b.WriteString("    shell: /bin/bash\n")
	if len(keys) > 0 {
		b.WriteString("    ssh_authorized_keys:\n")
		for _, k := range keys {
			fmt.Fprintf(&b, "      - %s\n", yamlQuote(k))
		}
	}

	hasStartup := strings.TrimSpace(cfg.StartupScript) != ""
	if hasStartup {
		b.WriteString("write_files:\n")
		b.WriteString("  - path: /var/lib/compute/startup.sh\n")
		b.WriteString("    permissions: '0755'\n")
		b.WriteString("    content: |\n")
		for _, line := range strings.Split(strings.ReplaceAll(cfg.StartupScript, "\r\n", "\n"), "\n") {
			b.WriteString("      ")
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}

	if hasAgent || hasStartup {
		b.WriteString("runcmd:\n")
		if hasAgent {
			port := cfg.AgentPort
			if port == 0 {
				port = 1024
			}
			// Offline provisioning: mount the CIDATA seed ISO and launch bundled compute-agent.
			b.WriteString("  - [sh, -c, 'mkdir -p /mnt/cidata && (mountpoint -q /mnt/cidata || mount -o ro /dev/disk/by-label/CIDATA /mnt/cidata || mount -o ro LABEL=CIDATA /mnt/cidata)']\n")
			b.WriteString("  - [sh, -c, 'install -m 0755 /mnt/cidata/compute-agent /usr/local/bin/compute-agent']\n")
			fmt.Fprintf(&b, "  - [sh, -c, 'if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then printf \"[Unit]\\nDescription=Compute Guest Agent\\nAfter=local-fs.target\\n[Service]\\nExecStart=/usr/local/bin/compute-agent --port %d\\nRestart=always\\n[Install]\\nWantedBy=multi-user.target\\n\" >/etc/systemd/system/compute-agent.service && systemctl daemon-reload && systemctl enable --now compute-agent.service; else nohup /usr/local/bin/compute-agent --port %d >/var/log/compute-agent.log 2>&1 & fi']\n", port, port)
		}
		if hasStartup {
			b.WriteString("  - [/var/lib/compute/startup.sh]\n")
		}
	}

	return b.String()
}

func buildNetworkConfigYAML(cfg CloudInitConfig) (string, error) {
	addr := strings.TrimSpace(cfg.StaticIP)
	if !strings.Contains(addr, "/") {
		parsed, err := netip.ParseAddr(addr)
		if err != nil {
			return "", fmt.Errorf("invalid static IP %q: %w", addr, err)
		}
		if parsed.Is4() {
			addr += "/24"
		} else {
			addr += "/64"
		}
	} else {
		if _, err := netip.ParsePrefix(addr); err != nil {
			return "", fmt.Errorf("invalid static CIDR %q: %w", addr, err)
		}
	}

	var b strings.Builder
	b.WriteString("version: 2\n")
	b.WriteString("ethernets:\n")
	b.WriteString("  eth0:\n")
	if mac := strings.TrimSpace(cfg.MAC); mac != "" {
		b.WriteString("    match:\n")
		fmt.Fprintf(&b, "      macaddress: %s\n", yamlQuote(mac))
		b.WriteString("    set-name: eth0\n")
	}
	b.WriteString("    dhcp4: false\n")
	b.WriteString("    addresses:\n")
	fmt.Fprintf(&b, "      - %s\n", yamlQuote(addr))
	if gw := strings.TrimSpace(cfg.Gateway); gw != "" {
		if _, err := netip.ParseAddr(gw); err != nil {
			return "", fmt.Errorf("invalid gateway IP %q: %w", gw, err)
		}
		b.WriteString("    routes:\n")
		b.WriteString("      - to: default\n")
		fmt.Fprintf(&b, "        via: %s\n", yamlQuote(gw))
	}
	if len(cfg.DNSServers) > 0 {
		validDNS := make([]string, 0, len(cfg.DNSServers))
		for _, dns := range cfg.DNSServers {
			d := strings.TrimSpace(dns)
			if d == "" {
				continue
			}
			if _, err := netip.ParseAddr(d); err != nil {
				return "", fmt.Errorf("invalid DNS server IP %q: %w", d, err)
			}
			validDNS = append(validDNS, d)
		}
		if len(validDNS) > 0 {
			b.WriteString("    nameservers:\n")
			b.WriteString("      addresses:\n")
			for _, d := range validDNS {
				fmt.Fprintf(&b, "        - %s\n", yamlQuote(d))
			}
		}
	}
	return b.String(), nil
}

func collectSSHKeys(single string, list []string) []string {
	seen := make(map[string]struct{})
	out := make([]string, 0, len(list)+1)
	add := func(raw string) {
		for _, k := range strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n") {
			k = strings.TrimSpace(k)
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
	add(single)
	for _, k := range list {
		add(k)
	}
	return out
}

func yamlQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func buildISO9660(volumeLabel string, files []isoFile, now time.Time) ([]byte, error) {
	// Pre-encode root directory entries with placeholder extent/size to compute
	// how many sectors the root directory spans.
	rootEntries := make([][]byte, 0, len(files)+2)
	dotSUSP := append(rrSP(), rrPX(rrModeDir, 2, 0, 0, 1)...)
	dotDotSUSP := rrPX(rrModeDir, 2, 0, 0, 1)

	dotRec, err := makeDirRecord(isoRootDirSector, isoSectorSize, now, 0x02, []byte{0x00}, dotSUSP)
	if err != nil {
		return nil, err
	}
	dotDotRec, err := makeDirRecord(isoRootDirSector, isoSectorSize, now, 0x02, []byte{0x01}, dotDotSUSP)
	if err != nil {
		return nil, err
	}
	rootEntries = append(rootEntries, dotRec, dotDotRec)

	for i, f := range files {
		susp := append(rrPX(f.mode, 1, 0, 0, uint32(i+2)), rrNM(f.rrName)...)
		rec, err := makeDirRecord(0, uint32(len(f.data)), now, 0x00, []byte(f.isoName), susp)
		if err != nil {
			return nil, err
		}
		rootEntries = append(rootEntries, rec)
	}

	rootDirSectors := packDirSectorCount(rootEntries)
	rootDirLen := uint32(rootDirSectors * isoSectorSize)

	// Assign contiguous extents to every file after the root directory.
	nextSector := uint32(isoRootDirSector + rootDirSectors)
	fileExtents := make([]uint32, len(files))
	for i, f := range files {
		fileExtents[i] = nextSector
		sectors := uint32((len(f.data) + isoSectorSize - 1) / isoSectorSize)
		if sectors == 0 {
			sectors = 1
		}
		nextSector += sectors
	}
	totalSectors := nextSector

	// Rebuild final root directory records with exact extents and root size.
	rootEntries[0], err = makeDirRecord(isoRootDirSector, rootDirLen, now, 0x02, []byte{0x00}, dotSUSP)
	if err != nil {
		return nil, err
	}
	rootEntries[1], err = makeDirRecord(isoRootDirSector, rootDirLen, now, 0x02, []byte{0x01}, dotDotSUSP)
	if err != nil {
		return nil, err
	}
	for i, f := range files {
		susp := append(rrPX(f.mode, 1, 0, 0, uint32(i+2)), rrNM(f.rrName)...)
		rootEntries[i+2], err = makeDirRecord(fileExtents[i], uint32(len(f.data)), now, 0x00, []byte(f.isoName), susp)
		if err != nil {
			return nil, err
		}
	}

	img := make([]byte, int(totalSectors)*isoSectorSize)

	// Primary Volume Descriptor at sector 16.
	pvdRootRec, err := makeDirRecord(isoRootDirSector, rootDirLen, now, 0x02, []byte{0x00}, nil)
	if err != nil {
		return nil, err
	}
	if len(pvdRootRec) != 34 {
		return nil, fmt.Errorf("unexpected PVD root dir record length %d (want 34)", len(pvdRootRec))
	}

	pvd := img[isoPVDSector*isoSectorSize : (isoPVDSector+1)*isoSectorSize]
	pvd[0] = 1
	copy(pvd[1:6], "CD001")
	pvd[6] = 1
	putPaddedASCII(pvd[8:40], isoSystemID)
	putPaddedASCII(pvd[40:72], volumeLabel)
	putBoth32(pvd[80:88], totalSectors)
	putBoth16(pvd[120:124], 1)             // Volume Set Size
	putBoth16(pvd[124:128], 1)             // Volume Sequence Number
	putBoth16(pvd[128:132], isoSectorSize) // Logical Block Size
	putBoth32(pvd[132:140], 10)            // Path Table Size (single root entry)
	binary.LittleEndian.PutUint32(pvd[140:144], isoPathLSector)
	binary.BigEndian.PutUint32(pvd[148:152], isoPathMSector)
	copy(pvd[156:190], pvdRootRec)
	putPaddedASCII(pvd[190:318], "")
	putPaddedASCII(pvd[318:446], "COMPUTE")
	putPaddedASCII(pvd[446:574], "COMPUTE-QEMU")
	putPaddedASCII(pvd[574:702], "CLOUD-INIT NOCLOUD")
	putPaddedASCII(pvd[702:739], "")
	putPaddedASCII(pvd[739:776], "")
	putPaddedASCII(pvd[776:813], "")
	copy(pvd[813:830], formatPVDDate(now))
	copy(pvd[830:847], formatPVDDate(now))
	copy(pvd[847:864], "0000000000000000\x00")
	copy(pvd[864:881], "0000000000000000\x00")
	pvd[881] = 1

	// Volume Descriptor Set Terminator at sector 17.
	term := img[isoTermSector*isoSectorSize : (isoTermSector+1)*isoSectorSize]
	term[0] = 255
	copy(term[1:6], "CD001")
	term[6] = 1

	// Type-L Path Table at sector 18.
	pathL := img[isoPathLSector*isoSectorSize : (isoPathLSector+1)*isoSectorSize]
	pathL[0] = 1
	pathL[1] = 0
	binary.LittleEndian.PutUint32(pathL[2:6], isoRootDirSector)
	binary.LittleEndian.PutUint16(pathL[6:8], 1)
	pathL[8] = 0
	pathL[9] = 0

	// Type-M Path Table at sector 19.
	pathM := img[isoPathMSector*isoSectorSize : (isoPathMSector+1)*isoSectorSize]
	pathM[0] = 1
	pathM[1] = 0
	binary.BigEndian.PutUint32(pathM[2:6], isoRootDirSector)
	binary.BigEndian.PutUint16(pathM[6:8], 1)
	pathM[8] = 0
	pathM[9] = 0

	// Root directory entries starting at sector 20.
	dirOff := isoRootDirSector * isoSectorSize
	curSectorOff := 0
	for _, rec := range rootEntries {
		if curSectorOff+len(rec) > isoSectorSize {
			dirOff += isoSectorSize
			curSectorOff = 0
		}
		copy(img[dirOff+curSectorOff:], rec)
		curSectorOff += len(rec)
	}

	// File contents at assigned extents.
	for i, f := range files {
		off := int(fileExtents[i]) * isoSectorSize
		copy(img[off:], f.data)
	}

	return img, nil
}

func packDirSectorCount(records [][]byte) int {
	sectors := 1
	used := 0
	for _, rec := range records {
		if used+len(rec) > isoSectorSize {
			sectors++
			used = 0
		}
		used += len(rec)
	}
	return sectors
}

func makeDirRecord(extent, dataLen uint32, ts time.Time, flags byte, fileID, susp []byte) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte(0) // Placeholder for length
	buf.WriteByte(0) // Extended attribute length

	var b8 [8]byte
	putBoth32(b8[:], extent)
	buf.Write(b8[:])
	putBoth32(b8[:], dataLen)
	buf.Write(b8[:])

	buf.Write(formatDirDate(ts))
	buf.WriteByte(flags)
	buf.WriteByte(0) // File unit size
	buf.WriteByte(0) // Interleave gap size

	var b4 [4]byte
	putBoth16(b4[:], 1) // Volume sequence number
	buf.Write(b4[:])

	buf.WriteByte(byte(len(fileID)))
	buf.Write(fileID)
	if len(fileID)%2 == 0 {
		buf.WriteByte(0) // Padding so subsequent fields start on even offset
	}
	if len(susp) > 0 {
		buf.Write(susp)
	}
	if buf.Len()%2 != 0 {
		buf.WriteByte(0)
	}
	if buf.Len() > 254 {
		return nil, fmt.Errorf("ISO9660 directory record exceeds 254 bytes (%d)", buf.Len())
	}
	out := buf.Bytes()
	out[0] = byte(len(out))
	return out, nil
}

// rrSP returns the SUSP Sharing Protocol indicator entry (7 bytes).
func rrSP() []byte {
	return []byte{'S', 'P', 7, 1, 0xBE, 0xEF, 0}
}

// rrPX returns a Rock Ridge RRIP 1.12 POSIX file attributes entry (44 bytes).
func rrPX(mode, nlink, uid, gid, serial uint32) []byte {
	b := make([]byte, 44)
	b[0], b[1], b[2], b[3] = 'P', 'X', 44, 1
	putBoth32(b[4:12], mode)
	putBoth32(b[12:20], nlink)
	putBoth32(b[20:28], uid)
	putBoth32(b[28:36], gid)
	putBoth32(b[36:44], serial)
	return b
}

// rrNM returns a Rock Ridge alternate name entry.
func rrNM(name string) []byte {
	b := make([]byte, 5+len(name))
	b[0], b[1] = 'N', 'M'
	b[2] = byte(len(b))
	b[3] = 1
	b[4] = 0 // flags
	copy(b[5:], name)
	return b
}

func putBoth16(dst []byte, v uint16) {
	binary.LittleEndian.PutUint16(dst[0:2], v)
	binary.BigEndian.PutUint16(dst[2:4], v)
}

func putBoth32(dst []byte, v uint32) {
	binary.LittleEndian.PutUint32(dst[0:4], v)
	binary.BigEndian.PutUint32(dst[4:8], v)
}

func putPaddedASCII(dst []byte, s string) {
	for i := range dst {
		dst[i] = ' '
	}
	copy(dst, strings.ToUpper(s))
}

func formatPVDDate(t time.Time) []byte {
	t = t.UTC()
	s := fmt.Sprintf("%04d%02d%02d%02d%02d%02d00\x00",
		t.Year(), int(t.Month()), t.Day(), t.Hour(), t.Minute(), t.Second())
	return []byte(s)
}

func formatDirDate(t time.Time) []byte {
	t = t.UTC()
	year := t.Year() - 1900
	if year < 0 {
		year = 0
	}
	return []byte{
		byte(year),
		byte(t.Month()),
		byte(t.Day()),
		byte(t.Hour()),
		byte(t.Minute()),
		byte(t.Second()),
		0, // UTC offset in 15-min intervals
	}
}
