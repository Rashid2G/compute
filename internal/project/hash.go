package project

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Rashid2G/compute/internal/runtime"
)

type envHashKV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type envHashPayload struct {
	Runtime         string      `json:"runtime"`
	BaseImageDigest string      `json:"base_image_digest"`
	TargetArch      string      `json:"target_arch"`
	Apt             []string    `json:"apt"`
	Apk             []string    `json:"apk"`
	Dnf             []string    `json:"dnf"`
	Setup           []string    `json:"setup"`
	Env             []envHashKV `json:"env"`
	CacheKeys       []envHashKV `json:"cache_keys"`
}

// ComputeEnvHash produces a deterministic environment cache identifier in the
// form "env_<32 hex chars>".
//
// The hash includes the canonical runtime, baseImageDigest, target node arch
// (defaulting to "amd64" only when empty; never runtime.GOARCH), sorted
// apt/apk/dnf packages, setup commands in order, sorted non-secret env entries,
// and SHA-256 digests of sorted cache_keys files. Secret values and scripts are
// intentionally excluded.
func ComputeEnvHash(cfg *Config, projectRoot, baseImageDigest, targetArch string) (string, error) {
	if cfg == nil {
		return "", errors.New("config is nil")
	}

	kind, err := runtime.NormalizeKind(cfg.Runtime)
	if err != nil {
		return "", fmt.Errorf("normalize runtime: %w", err)
	}

	arch := strings.ToLower(strings.TrimSpace(targetArch))
	if arch == "" {
		arch = "amd64"
	}

	secretSet := make(map[string]struct{}, len(cfg.Dependencies.Secrets))
	for _, s := range cfg.Dependencies.Secrets {
		secretSet[s] = struct{}{}
	}

	envEntries := make([]envHashKV, 0, len(cfg.Dependencies.Env))
	for k, v := range cfg.Dependencies.Env {
		if _, isSecret := secretSet[k]; isSecret {
			// Defense in depth: never mix secret values into the env hash.
			continue
		}
		envEntries = append(envEntries, envHashKV{Key: k, Value: v})
	}
	sort.Slice(envEntries, func(i, j int) bool {
		return envEntries[i].Key < envEntries[j].Key
	})

	resolvedRoot := ""
	if strings.TrimSpace(projectRoot) != "" {
		absRoot, absErr := filepath.Abs(projectRoot)
		if absErr != nil {
			return "", fmt.Errorf("resolve project root %q: %w", projectRoot, absErr)
		}
		if evalRoot, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
			resolvedRoot = evalRoot
		} else {
			resolvedRoot = absRoot
		}
	}

	cacheKeyPaths := sortedUniqueStrings(cfg.Dependencies.CacheKeys)
	cacheEntries := make([]envHashKV, 0, len(cacheKeyPaths))
	for _, rawKey := range cacheKeyPaths {
		if err := validateRelativeProjectPath(rawKey); err != nil {
			return "", fmt.Errorf("cache key %q: %w", rawKey, err)
		}
		cleaned := path.Clean(rawKey)
		digest := "<missing>"
		if resolvedRoot != "" {
			fullPath := filepath.Join(resolvedRoot, filepath.FromSlash(cleaned))
			fileDigest, hashErr := hashCacheKeyFile(resolvedRoot, fullPath)
			if hashErr != nil {
				return "", fmt.Errorf("hash cache key %q: %w", cleaned, hashErr)
			}
			digest = fileDigest
		}
		cacheEntries = append(cacheEntries, envHashKV{Key: cleaned, Value: digest})
	}

	payload := envHashPayload{
		Runtime:         string(kind),
		BaseImageDigest: strings.TrimSpace(baseImageDigest),
		TargetArch:      arch,
		Apt:             sortedCopy(cfg.Dependencies.Apt),
		Apk:             sortedCopy(cfg.Dependencies.Apk),
		Dnf:             sortedCopy(cfg.Dependencies.Dnf),
		Setup:           append([]string(nil), cfg.Dependencies.Setup...),
		Env:             envEntries,
		CacheKeys:       cacheEntries,
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal canonical env payload: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return "env_" + hex.EncodeToString(sum[:])[:32], nil
}

func hashCacheKeyFile(resolvedRoot, fullPath string) (string, error) {
	info, err := os.Lstat(fullPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "<missing>", nil
		}
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, err := filepath.EvalSymlinks(fullPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return "<missing>", nil
			}
			return "", err
		}
		if !isWithinRoot(resolvedRoot, target) {
			return "", errors.New("symlink escapes project root")
		}
		info, err = os.Stat(target)
		if err != nil {
			return "", err
		}
		fullPath = target
	}
	if info.IsDir() {
		return "", errors.New("cache key path is a directory")
	}

	f, err := openFileNoFollow(fullPath, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func sortedCopy(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	sort.Strings(out)
	return out
}

func sortedUniqueStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
