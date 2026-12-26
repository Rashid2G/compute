package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Rashid2G/compute/pkg/api"
)

var downloadFilenameRe = regexp.MustCompile(`^(compute|compute-worker|compute-agent)-linux-(amd64|arm64)(\.sha256)?$`)

// ServeJoinInstallScript handles GET /api/v1/join/install.sh (public, unauthenticated).
// The served installer script never embeds secrets or tokens.
func (d *Deps) ServeJoinInstallScript(w http.ResponseWriter, r *http.Request) {
	if len(d.InstallScript) == 0 {
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "install script not configured", TraceID(r)))
		return
	}
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(d.InstallScript)
	}
}

// ServeBinaryDownload handles GET /api/v1/downloads/{filename} (public, read-only mirror)
// so remote worker hosts can self-bootstrap binaries directly from the control plane.
func (d *Deps) ServeBinaryDownload(w http.ResponseWriter, r *http.Request) {
	rawName := r.PathValue("filename")
	if rawName == "" || strings.Contains(rawName, "/") || strings.Contains(rawName, "\\") || strings.Contains(rawName, "..") {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "invalid download filename", TraceID(r)))
		return
	}
	m := downloadFilenameRe.FindStringSubmatch(rawName)
	if m == nil {
		WriteJSON(w, http.StatusBadRequest, api.NewAPIError(api.ErrCodeBadRequest, "disallowed download filename", TraceID(r)))
		return
	}

	shortBin := m[1]
	arch := m[2]
	isSHA256 := m[3] == ".sha256"

	// Reconstruct canonical filenames purely from validated regex capture groups.
	baseBinFilename := shortBin + "-linux-" + arch
	targetFilename := baseBinFilename
	if isSHA256 {
		targetFilename += ".sha256"
	}

	dirs := d.downloadSearchDirs()

	// 1. Direct match in configured downloads directory (or <DataDir>/data/downloads fallback).
	for _, dir := range dirs {
		cand := filepath.Join(dir, targetFilename)
		if isRegularFile(cand) {
			serveDownloadFile(w, r, cand, targetFilename, isSHA256)
			return
		}
	}

	// 2. If .sha256 was requested and only the binary exists in downloads dir, compute on the fly.
	if isSHA256 {
		for _, dir := range dirs {
			binCand := filepath.Join(dir, baseBinFilename)
			if isRegularFile(binCand) {
				serveComputedSHA256(w, r, binCand, baseBinFilename)
				return
			}
		}
	}

	// 3. For the control-plane host's own architecture, fall back to sibling binary or PATH.
	if arch == runtime.GOARCH {
		if localBin, ok := findLocalBinary(shortBin); ok {
			if isSHA256 {
				serveComputedSHA256(w, r, localBin, baseBinFilename)
			} else {
				serveDownloadFile(w, r, localBin, baseBinFilename, false)
			}
			return
		}
	}

	WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, fmt.Sprintf("%s is not available on this control plane", targetFilename), TraceID(r)))
}

func (d *Deps) downloadSearchDirs() []string {
	dl := strings.TrimSpace(d.DownloadsDir)
	if dl == "" {
		return nil
	}
	clean := filepath.Clean(dl)
	dirs := []string{clean}
	parent := filepath.Dir(clean)
	if parent != "" && parent != "." && parent != clean {
		legacy := filepath.Join(parent, "data", "downloads")
		if legacy != clean {
			dirs = append(dirs, legacy)
		}
	}
	return dirs
}

func isRegularFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

func findLocalBinary(name string) (string, bool) {
	if exe, err := os.Executable(); err == nil && exe != "" {
		cand := filepath.Join(filepath.Dir(exe), name)
		if isRegularFile(cand) {
			return cand, true
		}
	}
	if found, err := exec.LookPath(name); err == nil && isRegularFile(found) {
		return found, true
	}
	return "", false
}

func serveDownloadFile(w http.ResponseWriter, r *http.Request, diskPath, downloadName string, isSHA256 bool) {
	f, err := os.Open(diskPath)
	if err != nil {
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "download file not found", TraceID(r)))
		return
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "download file unavailable", TraceID(r)))
		return
	}

	if isSHA256 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, downloadName, fi.ModTime(), f)
}

func serveComputedSHA256(w http.ResponseWriter, r *http.Request, binPath, baseBinFilename string) {
	f, err := os.Open(binPath)
	if err != nil {
		WriteJSON(w, http.StatusNotFound, api.NewAPIError(api.ErrCodeNotFound, "binary file not found", TraceID(r)))
		return
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		WriteJSON(w, http.StatusInternalServerError, api.NewAPIError(api.ErrCodeInternalError, "compute sha256: "+err.Error(), TraceID(r)))
		return
	}

	line := fmt.Sprintf("%s  %s\n", hex.EncodeToString(h.Sum(nil)), baseBinFilename)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, line)
	}
}
