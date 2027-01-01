package qemu

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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

	rrModeDir  uint32 = 0o040755
	rrModeFile uint32 = 0o100644
)

// CloudInitConfig holds the NoCloud seed metadata for a QEMU VM.
type CloudInitConfig struct {
	InstanceID    string
	Hostname      string
	SSHPublicKey  string
	StartupScript string
	StaticIP      string
	Gateway       string
	DNSServers    []string
	MAC           string
}

type isoFile struct {
	isoName string
	rrName  string
	mode    uint32
	data    []byte
}

// GenerateSeedISO writes a pure-Go ISO9660 + Rock Ridge NoCloud seed ISO ("CIDATA")
// containing meta-data, user-data, and optional network-config.
func GenerateSeedISO(outPath string, cfg CloudInitConfig) error {
	if strings.TrimSpace(outPath) == "" {
		return errors.New("qemu: seed ISO output path is required")
	}
	instanceID := strings.TrimSpace(cfg.InstanceID)
	if instanceID == "" {
		return errors.New("qemu: cloud-init instance ID is required")
	}
	hostname := strings.TrimSpace(cfg.Hostname)
	if hostname == "" {
		hostname = instanceID
	}

	files := []isoFile{
		{
			isoName: "META_DAT.;1",
			rrName:  "meta-data",
			mode:    rrModeFile,
			data:    []byte(fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", yamlScalar(instanceID), yamlScalar(hostname))),
		},
		{
			isoName: "USER_DAT.;1",
			rrName:  "user-data",
			mode:    rrModeFile,
			data:    []byte(buildUserData(cfg, hostname)),
		},
	}

	if strings.TrimSpace(cfg.StaticIP) != "" {
		files = append(files, isoFile{
			isoName: "NETWORK_.CFG;1",
			rrName:  "network-config",
			mode:    rrModeFile,
			data:    []byte(buildNetworkConfig(cfg)),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		return files[i].isoName < files[j].isoName
	})

	now := time.Now().UTC()
	nextSector := uint32(isoRootDirSector + 1)
	fileSectors := make([]uint32, len(files))
	for i, f := range files {
		fileSectors[i] = nextSector
		sectors := uint32((len(f.data) + isoSectorSize - 1) / isoSectorSize)
		if sectors == 0 {
			sectors = 1
		}
		nextSector += sectors
	}
	totalSectors := nextSector

	var rootBuf bytes.Buffer
	rootSelf := makeDirRecord([]byte{0x00}, isoRootDirSector, isoSectorSize, 0x02, now, rrEntries(rrModeDir, "", true))
	rootParent := makeDirRecord([]byte{0x01}, isoRootDirSector, isoSectorSize, 0x02, now, rrEntries(rrModeDir, "", false))
	rootBuf.Write(rootSelf)
	rootBuf.Write(rootParent)
	for i, f := range files {
		rec := makeDirRecord([]byte(f.isoName), fileSectors[i], uint32(len(f.data)), 0x00, now, rrEntries(f.mode, f.rrName, false))
		rootBuf.Write(rec)
	}
	rootBytes := padToSector(rootBuf.Bytes())

	iso := make([]byte, int(totalSectors)*isoSectorSize)

	// Primary Volume Descriptor at sector 16.
	pvd := iso[isoPVDSector*isoSectorSize : (isoPVDSector+1)*isoSectorSize]
	pvd[0] = 0x01
	copy(pvd[1:6], "CD001")
	pvd[6] = 0x01
	copyPadded(pvd[8:40], isoSystemID)
	copyPadded(pvd[40:72], isoVolumeLabel)
	putBoth32(pvd[80:88], totalSectors)
	putBoth16(pvd[120:124], 1)
	putBoth16(pvd[124:128], 1)
	putBoth16(pvd[128:132], isoSectorSize)
	putBoth32(pvd[132:140], 10)
	binary.LittleEndian.PutUint32(pvd[140:144], isoPathLSector)
	binary.BigEndian.PutUint32(pvd[148:152], isoPathMSector)
	rootEntry := makeDirRecord([]byte{0x00}, isoRootDirSector, uint32(len(rootBytes)), 0x02, now, nil)
	copy(pvd[156:190], rootEntry)

	// Volume Descriptor Set Terminator at sector 17.
	term := iso[isoTermSector*isoSectorSize : (isoTermSector+1)*isoSectorSize]
	term[0] = 0xFF
	copy(term[1:6], "CD001")
	term[6] = 0x01

	// Path tables (L and M).
	ptL := iso[isoPathLSector*isoSectorSize:]
	ptL[0] = 1
	binary.LittleEndian.PutUint32(ptL[2:6], isoRootDirSector)
	binary.LittleEndian.PutUint16(ptL[6:8], 1)

	ptM := iso[isoPathMSector*isoSectorSize:]
	ptM[0] = 1
	binary.BigEndian.PutUint32(ptM[2:6], isoRootDirSector)
	binary.BigEndian.PutUint16(ptM[6:8], 1)

	// Root directory at sector 20.
	copy(iso[isoRootDirSector*isoSectorSize:], rootBytes)

	// File contents.
	for i, f := range files {
		copy(iso[int(fileSectors[i])*isoSectorSize:], f.data)
	}

	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return err
	}
	return atomicWriteFile(outPath, iso, 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// yamlScalar encodes s as a JSON string, which is always a valid YAML 1.2
// double-quoted scalar and prevents newline/YAML-structure injection or Go-only
// escape sequences (\xNN).
func yamlScalar(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func buildUserData(cfg CloudInitConfig, hostname string) string {
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	b.WriteString(fmt.Sprintf("hostname: %s\n", yamlScalar(hostname)))
	b.WriteString("manage_etc_hosts: true\n")
	if rawKeys := strings.TrimSpace(cfg.SSHPublicKey); rawKeys != "" {
		var keys []string
		for _, line := range strings.Split(rawKeys, "\n") {
			if k := strings.TrimSpace(strings.TrimRight(line, "\r")); k != "" {
				keys = append(keys, k)
			}
		}
		if len(keys) > 0 {
			b.WriteString("ssh_authorized_keys:\n")
			for _, k := range keys {
				b.WriteString(fmt.Sprintf("  - %s\n", yamlScalar(k)))
			}
		}
	}
	if script := strings.TrimSpace(cfg.StartupScript); script != "" {
		b.WriteString("runcmd:\n")
		b.WriteString("  - [\"/bin/sh\", \"-c\", " + yamlScalar(script) + "]\n")
	}
	return b.String()
}

func buildNetworkConfig(cfg CloudInitConfig) string {
	ip := strings.TrimSpace(cfg.StaticIP)
	if ip != "" && !strings.Contains(ip, "/") {
		ip += "/24"
	}
	var b strings.Builder
	b.WriteString("version: 2\nethernets:\n  eth0:\n")
	if mac := strings.TrimSpace(cfg.MAC); mac != "" {
		b.WriteString(fmt.Sprintf("    match:\n      macaddress: %s\n", yamlScalar(strings.ToLower(mac))))
		b.WriteString("    set-name: eth0\n")
	}
	b.WriteString("    dhcp4: false\n")
	b.WriteString(fmt.Sprintf("    addresses:\n      - %s\n", yamlScalar(ip)))
	if gw := strings.TrimSpace(cfg.Gateway); gw != "" {
		b.WriteString(fmt.Sprintf("    routes:\n      - to: default\n        via: %s\n", yamlScalar(gw)))
	}
	var dns []string
	for _, srv := range cfg.DNSServers {
		if s := strings.TrimSpace(srv); s != "" {
			dns = append(dns, s)
		}
	}
	if len(dns) > 0 {
		b.WriteString("    nameservers:\n      addresses:\n")
		for _, s := range dns {
			b.WriteString(fmt.Sprintf("        - %s\n", yamlScalar(s)))
		}
	}
	return b.String()
}

func makeDirRecord(name []byte, lba, size uint32, flags byte, t time.Time, susp []byte) []byte {
	baseLen := 33 + len(name)
	if baseLen%2 == 1 {
		baseLen++
	}
	totalLen := baseLen + len(susp)
	if totalLen%2 == 1 {
		totalLen++
	}
	rec := make([]byte, totalLen)
	rec[0] = byte(totalLen)
	putBoth32(rec[2:10], lba)
	putBoth32(rec[10:18], size)
	rec[18] = byte(t.Year() - 1900)
	rec[19] = byte(t.Month())
	rec[20] = byte(t.Day())
	rec[21] = byte(t.Hour())
	rec[22] = byte(t.Minute())
	rec[23] = byte(t.Second())
	rec[25] = flags
	putBoth16(rec[28:32], 1)
	rec[32] = byte(len(name))
	copy(rec[33:33+len(name)], name)
	copy(rec[baseLen:], susp)
	return rec
}

func rrEntries(mode uint32, name string, isRootSelf bool) []byte {
	var buf bytes.Buffer
	if isRootSelf {
		buf.Write([]byte{'S', 'P', 7, 1, 0xBE, 0xEF, 0})
		buf.Write([]byte{'R', 'R', 5, 1, 0x09})
	}
	px := make([]byte, 36)
	px[0], px[1], px[2], px[3] = 'P', 'X', 36, 1
	putBoth32(px[4:12], mode)
	putBoth32(px[12:20], 1)
	buf.Write(px)
	if name != "" {
		nm := make([]byte, 5+len(name))
		nm[0], nm[1], nm[2], nm[3], nm[4] = 'N', 'M', byte(len(nm)), 1, 0
		copy(nm[5:], name)
		buf.Write(nm)
	}
	return buf.Bytes()
}

func copyPadded(dst []byte, s string) {
	for i := range dst {
		dst[i] = ' '
	}
	copy(dst, s)
}

func putBoth16(dst []byte, v uint16) {
	binary.LittleEndian.PutUint16(dst[0:2], v)
	binary.BigEndian.PutUint16(dst[2:4], v)
}

func putBoth32(dst []byte, v uint32) {
	binary.LittleEndian.PutUint32(dst[0:4], v)
	binary.BigEndian.PutUint32(dst[4:8], v)
}

func padToSector(b []byte) []byte {
	rem := len(b) % isoSectorSize
	if rem == 0 && len(b) > 0 {
		return b
	}
	pad := isoSectorSize - rem
	return append(b, make([]byte, pad)...)
}
