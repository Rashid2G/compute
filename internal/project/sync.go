package project

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ManifestFileName is the file used to persist the last host-synced file set
// so delta deletes never remove untracked guest build caches.
const ManifestFileName = ".compute-sync-manifest"

// SyncManifest maps forward-slash relative workspace paths to SHA-256 hex digests.
type SyncManifest struct {
	Files map[string]string `json:"files"`
}

// LoadSyncManifest reads .compute-sync-manifest from projectRoot. If the file
// does not exist yet, it returns an empty initialized manifest and nil error.
func LoadSyncManifest(projectRoot string) (SyncManifest, error) {
	manifestPath := filepath.Join(projectRoot, ManifestFileName)
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return SyncManifest{Files: map[string]string{}}, nil
		}
		return SyncManifest{}, fmt.Errorf("read sync manifest: %w", err)
	}
	var m SyncManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return SyncManifest{}, fmt.Errorf("parse sync manifest: %w", err)
	}
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	return m, nil
}

// SaveSyncManifest atomically persists m to .compute-sync-manifest in projectRoot.
func SaveSyncManifest(projectRoot string, m SyncManifest) error {
	if m.Files == nil {
		m.Files = map[string]string{}
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal sync manifest: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(projectRoot, ManifestFileName+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp sync manifest: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp sync manifest: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp sync manifest: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp sync manifest: %w", err)
	}
	manifestPath := filepath.Join(projectRoot, ManifestFileName)
	if err := os.Rename(tmpPath, manifestPath); err != nil {
		return fmt.Errorf("rename sync manifest: %w", err)
	}
	cleanup = false
	return nil
}

// ScanWorkspace walks root and computes SHA-256 hashes for regular workspace
// files, honoring .gitignore rules (when RespectGitignore is true) and cfg.Ignore.
// It always skips .git and .compute-sync-manifest, and returns an error if any
// symlink escapes root.
func ScanWorkspace(root string, cfg WorkspaceSpec) (SyncManifest, error) {
	absRoot, err := resolveRootDir(root)
	if err != nil {
		return SyncManifest{}, err
	}

	respectGitignore := cfg.ShouldRespectGitignore()
	matcher := &ignoreMatcher{}
	for _, pat := range cfg.Ignore {
		matcher.addPattern("", pat)
	}

	manifest := SyncManifest{Files: map[string]string{}}
	loadedGitignore := map[string]bool{}
	ignoredDirs := map[string]bool{}

	err = filepath.WalkDir(absRoot, func(currPath string, d fs.DirEntry, walkErr error) error {
		relOS, relErr := filepath.Rel(absRoot, currPath)
		if walkErr != nil {
			if relErr == nil && relOS != "." {
				rel := filepath.ToSlash(relOS)
				base := path.Base(rel)
				if base == ".git" || rel == ManifestFileName {
					if d != nil && d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
				isDir := d != nil && d.IsDir()
				parentRel := path.Dir(rel)
				if parentRel == "." {
					parentRel = ""
				}
				if matcher.isIgnored(rel, isDir) || ignoredDirs[parentRel] || isUnderIgnoredDir(rel, ignoredDirs) {
					if isDir {
						return filepath.SkipDir
					}
					return nil
				}
			}
			return walkErr
		}
		if relErr != nil {
			return relErr
		}
		if relOS == "." {
			if respectGitignore {
				if err := loadDirGitignore(absRoot, "", matcher, loadedGitignore); err != nil {
					return err
				}
			}
			return nil
		}

		rel := filepath.ToSlash(relOS)
		base := d.Name()

		// Always skip .git and the sync manifest itself.
		if base == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if rel == ManifestFileName {
			return nil
		}

		parentRel := path.Dir(rel)
		if parentRel == "." {
			parentRel = ""
		}
		if respectGitignore {
			if err := loadDirGitignore(absRoot, parentRel, matcher, loadedGitignore); err != nil {
				return err
			}
		}

		isDir := d.IsDir()
		ignored := matcher.isIgnored(rel, isDir)
		if !ignored && ignoredDirs[parentRel] {
			ignored = !matcher.isExplicitlyUnignored(rel, isDir)
		}
		if ignored {
			if isDir {
				ignoredDirs[rel] = true
				if !matcher.mayUnignoreUnder(rel) {
					return filepath.SkipDir
				}
			}
			return nil
		}

		// Reject symlink escapes on non-ignored paths; never follow or manifest in-root symlinks.
		if d.Type()&os.ModeSymlink != 0 {
			if err := checkSymlinkEscape(absRoot, currPath, rel); err != nil {
				return err
			}
			return nil
		}

		if isDir {
			if respectGitignore {
				if err := loadDirGitignore(absRoot, rel, matcher, loadedGitignore); err != nil {
					return err
				}
			}
			return nil
		}

		if !d.Type().IsRegular() {
			return nil
		}

		digest, err := hashRegularFile(currPath)
		if err != nil {
			return fmt.Errorf("hash %s: %w", rel, err)
		}
		manifest.Files[rel] = digest
		return nil
	})
	if err != nil {
		return SyncManifest{}, err
	}
	return manifest, nil
}

// ComputeSyncDelta compares the previous host sync manifest against the current
// host workspace manifest.
//
// changedOrAdded contains paths that are new or whose SHA-256 hash changed.
// deleted contains ONLY paths that existed in prev (previously synced from the
// host) and are absent in curr — untracked guest build caches (such as target/,
// node_modules/, and .cache/) are never included in deleted.
func ComputeSyncDelta(prev, curr SyncManifest) (changedOrAdded []string, deleted []string) {
	for rel, currHash := range curr.Files {
		if prevHash, ok := prev.Files[rel]; !ok || prevHash != currHash {
			changedOrAdded = append(changedOrAdded, rel)
		}
	}
	for rel := range prev.Files {
		if _, ok := curr.Files[rel]; !ok {
			deleted = append(deleted, rel)
		}
	}
	sort.Strings(changedOrAdded)
	sort.Strings(deleted)
	return changedOrAdded, deleted
}

// CreateDeltaTar writes a gzip-compressed tar archive containing the specified
// relative files from root to w. Symlinks, special files, and escaping paths
// are rejected.
func CreateDeltaTar(root string, files []string, w io.Writer) error {
	if w == nil {
		return errors.New("tar writer is nil")
	}
	absRoot, err := resolveRootDir(root)
	if err != nil {
		return err
	}

	gzw := gzip.NewWriter(w)
	tw := tar.NewWriter(gzw)

	unique := sortedUniqueStrings(files)
	for _, raw := range unique {
		cleaned, err := cleanDeltaPath(raw)
		if err != nil {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("invalid delta file %q: %w", raw, err)
		}

		fullPath := filepath.Join(absRoot, filepath.FromSlash(cleaned))
		if !isWithinRoot(absRoot, fullPath) {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("delta file %q escapes workspace root", cleaned)
		}

		info, err := os.Lstat(fullPath)
		if err != nil {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("stat delta file %q: %w", cleaned, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("refusing to archive symlink %q", cleaned)
		}
		if !info.Mode().IsRegular() {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("refusing to archive non-regular file %q", cleaned)
		}

		f, err := openFileNoFollow(fullPath, os.O_RDONLY, 0)
		if err != nil {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("open delta file %q: %w", cleaned, err)
		}
		fi, err := f.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			_ = f.Close()
			_ = tw.Close()
			_ = gzw.Close()
			if err != nil {
				return fmt.Errorf("stat opened delta file %q: %w", cleaned, err)
			}
			return fmt.Errorf("opened delta file %q is not regular", cleaned)
		}

		hdr := &tar.Header{
			Name:     cleaned,
			Mode:     int64(fi.Mode().Perm() & 0o777),
			Size:     fi.Size(),
			ModTime:  fi.ModTime(),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			_ = f.Close()
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("write tar header for %q: %w", cleaned, err)
		}
		if _, err := io.Copy(tw, f); err != nil {
			_ = f.Close()
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("write tar payload for %q: %w", cleaned, err)
		}
		if err := f.Close(); err != nil {
			_ = tw.Close()
			_ = gzw.Close()
			return fmt.Errorf("close delta file %q: %w", cleaned, err)
		}
	}

	if err := tw.Close(); err != nil {
		_ = gzw.Close()
		return fmt.Errorf("close tar writer: %w", err)
	}
	if err := gzw.Close(); err != nil {
		return fmt.Errorf("close gzip writer: %w", err)
	}
	return nil
}

// SafeExtractOutputs extracts a tar stream into projectRoot with strict
// containment and hardening checks:
//   - Rejects absolute paths, '..' traversal, backslashes, and NUL bytes.
//   - Rejects symlinks, hardlinks, device nodes, FIFOs, and unknown entry types.
//   - Forbids overwriting .git / .git/... or compute.json.
//   - Rejects paths outside allowedPrefixes when allowedPrefixes is non-empty.
//   - Verifies every parent directory component is not a symlink escaping projectRoot.
//   - Opens destination files with O_NOFOLLOW (preventing symlink target clobber).
//   - Strips setuid, setgid, and sticky mode bits (mode & 0o777).
func SafeExtractOutputs(tarReader io.Reader, projectRoot string, allowedPrefixes []string) ([]string, error) {
	if tarReader == nil {
		return nil, errors.New("tar reader is nil")
	}
	absRoot, err := resolveRootDir(projectRoot)
	if err != nil {
		return nil, err
	}

	normalizedPrefixes := make([]string, 0, len(allowedPrefixes))
	for _, rawPrefix := range allowedPrefixes {
		if err := validateRelativeProjectPath(rawPrefix); err != nil {
			return nil, fmt.Errorf("invalid allowed prefix %q: %w", rawPrefix, err)
		}
		normalizedPrefixes = append(normalizedPrefixes, path.Clean(rawPrefix))
	}

	tr := tar.NewReader(tarReader)
	extracted := make([]string, 0)

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return extracted, fmt.Errorf("read tar entry: %w", err)
		}

		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA, tar.TypeDir:
		case tar.TypeSymlink:
			return extracted, fmt.Errorf("refusing symlink entry %q", hdr.Name)
		case tar.TypeLink:
			return extracted, fmt.Errorf("refusing hardlink entry %q", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return extracted, fmt.Errorf("refusing special file entry %q (type %q)", hdr.Name, hdr.Typeflag)
		default:
			return extracted, fmt.Errorf("refusing unsupported tar entry %q (type %q)", hdr.Name, hdr.Typeflag)
		}

		// Allow root directory header "." or "./" only for directory entries.
		if hdr.Typeflag == tar.TypeDir && (hdr.Name == "." || hdr.Name == "./") {
			continue
		}

		cleaned, err := validateExtractPath(hdr.Name)
		if err != nil {
			return extracted, fmt.Errorf("reject tar path %q: %w", hdr.Name, err)
		}

		if len(normalizedPrefixes) > 0 && !matchesAllowedPrefix(cleaned, normalizedPrefixes, hdr.Typeflag == tar.TypeDir) {
			return extracted, fmt.Errorf("tar path %q is outside allowed output prefixes", cleaned)
		}

		if hdr.Typeflag == tar.TypeDir {
			if err := ensureSafeDir(absRoot, cleaned); err != nil {
				return extracted, fmt.Errorf("create output dir %q: %w", cleaned, err)
			}
			continue
		}

		parentDir := path.Dir(cleaned)
		if parentDir != "." && parentDir != "" {
			if err := ensureSafeDir(absRoot, parentDir); err != nil {
				return extracted, fmt.Errorf("prepare output parent for %q: %w", cleaned, err)
			}
		}

		targetPath := filepath.Join(absRoot, filepath.FromSlash(cleaned))
		if !isWithinRoot(absRoot, targetPath) {
			return extracted, fmt.Errorf("output path %q escapes project root", cleaned)
		}

		safeMode := os.FileMode(hdr.Mode) & 0o777
		f, err := openFileNoFollow(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return extracted, fmt.Errorf("open output file %q: %w", cleaned, err)
		}

		fi, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return extracted, fmt.Errorf("stat output file %q: %w", cleaned, err)
		}
		if !fi.Mode().IsRegular() {
			_ = f.Close()
			return extracted, fmt.Errorf("output path %q is not a regular file", cleaned)
		}

		if _, err := io.Copy(f, tr); err != nil {
			_ = f.Close()
			return extracted, fmt.Errorf("write output file %q: %w", cleaned, err)
		}
		if err := f.Chmod(safeMode); err != nil {
			_ = f.Close()
			return extracted, fmt.Errorf("chmod output file %q: %w", cleaned, err)
		}
		if err := f.Close(); err != nil {
			return extracted, fmt.Errorf("close output file %q: %w", cleaned, err)
		}

		extracted = append(extracted, cleaned)
	}

	return extracted, nil
}

func resolveRootDir(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("root directory must not be empty")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve root directory %q: %w", root, err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", fmt.Errorf("resolve root symlinks %q: %w", root, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat root directory %q: %w", root, err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("root path %q is not a directory", root)
	}
	return resolved, nil
}

func isWithinRoot(root, candidate string) bool {
	cleanRoot := filepath.Clean(root)
	cleanCand := filepath.Clean(candidate)
	if cleanCand == cleanRoot {
		return true
	}
	return strings.HasPrefix(cleanCand, cleanRoot+string(filepath.Separator))
}

func checkSymlinkEscape(absRoot, fullPath, rel string) error {
	target, err := filepath.EvalSymlinks(fullPath)
	if err == nil {
		if !isWithinRoot(absRoot, target) {
			return fmt.Errorf("symlink %q escapes workspace root", rel)
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("resolve symlink %q: %w", rel, err)
	}

	// Dangling symlink: inspect raw link target to detect escape attempts.
	rawTarget, readErr := os.Readlink(fullPath)
	if readErr != nil {
		return fmt.Errorf("read symlink %q: %w", rel, readErr)
	}
	var joined string
	if filepath.IsAbs(rawTarget) {
		joined = filepath.Clean(rawTarget)
	} else {
		joined = filepath.Clean(filepath.Join(filepath.Dir(fullPath), rawTarget))
	}
	if !isWithinRoot(absRoot, joined) {
		return fmt.Errorf("dangling symlink %q escapes workspace root", rel)
	}
	return nil
}

func cleanDeltaPath(raw string) (string, error) {
	if raw == "" || strings.TrimSpace(raw) == "" {
		return "", errors.New("path must not be empty")
	}
	if strings.ContainsRune(raw, '\x00') {
		return "", errors.New("path must not contain NUL bytes")
	}
	if filepath.IsAbs(raw) || strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, `\`) {
		return "", errors.New("absolute paths are not allowed")
	}
	if strings.ContainsRune(raw, '\\') {
		return "", errors.New("backslashes are not allowed")
	}
	for _, seg := range strings.Split(raw, "/") {
		if seg == ".." {
			return "", errors.New("path traversal ('..') is not allowed")
		}
	}
	cleaned := path.Clean(raw)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", errors.New("path must stay within workspace root")
	}
	return cleaned, nil
}

func validateExtractPath(raw string) (string, error) {
	trimmed := strings.TrimSuffix(raw, "/")
	if err := validateRelativeProjectPath(trimmed); err != nil {
		return "", err
	}
	return path.Clean(trimmed), nil
}

func matchesAllowedPrefix(cleaned string, prefixes []string, isDir bool) bool {
	for _, p := range prefixes {
		if cleaned == p || strings.HasPrefix(cleaned, p+"/") {
			return true
		}
		// Allow creating parent directory entries leading to an allowed prefix.
		if isDir && strings.HasPrefix(p, cleaned+"/") {
			return true
		}
	}
	return false
}

func ensureSafeDir(absRoot, relDir string) error {
	parts := strings.Split(relDir, "/")
	curr := absRoot
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." || seg == ".git" {
			return fmt.Errorf("forbidden directory segment %q", seg)
		}
		curr = filepath.Join(curr, seg)
		info, err := os.Lstat(curr)
		if errors.Is(err, os.ErrNotExist) {
			if mkErr := os.Mkdir(curr, 0o755); mkErr != nil {
				return mkErr
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory component %q", curr)
		}
		if !info.IsDir() {
			return fmt.Errorf("directory component %q is not a directory", curr)
		}
		resolved, err := filepath.EvalSymlinks(curr)
		if err != nil {
			return err
		}
		if !isWithinRoot(absRoot, resolved) {
			return fmt.Errorf("directory component %q escapes project root", curr)
		}
	}
	return nil
}

func hashRegularFile(fullPath string) (string, error) {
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

type ignoreRule struct {
	baseDir    string
	rawPattern string
	negated    bool
	dirOnly    bool
	anchored   bool
	regex      *regexp.Regexp
}

type ignoreMatcher struct {
	rules []ignoreRule
}

func (m *ignoreMatcher) addPattern(baseDir, rawLine string) {
	line := strings.TrimRight(rawLine, "\r\n")
	if strings.TrimSpace(line) == "" {
		return
	}
	if strings.HasPrefix(line, "#") {
		return
	}
	escapedBang := false
	if strings.HasPrefix(line, `\#`) {
		line = line[1:]
	} else if strings.HasPrefix(line, `\!`) {
		line = line[1:]
		escapedBang = true
	}

	negated := false
	if !escapedBang && strings.HasPrefix(line, "!") {
		negated = true
		line = line[1:]
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}

	dirOnly := false
	if strings.HasSuffix(line, "/") {
		dirOnly = true
		line = strings.TrimSuffix(line, "/")
	}
	if line == "" {
		return
	}

	anchored := false
	if strings.HasPrefix(line, "/") {
		anchored = true
		line = strings.TrimPrefix(line, "/")
	} else if strings.Contains(line, "/") {
		anchored = true
	}

	re, err := compileIgnoreRegex(line)
	if err != nil {
		return
	}

	m.rules = append(m.rules, ignoreRule{
		baseDir:    baseDir,
		rawPattern: line,
		negated:    negated,
		dirOnly:    dirOnly,
		anchored:   anchored,
		regex:      re,
	})
}

func (m *ignoreMatcher) isIgnored(rel string, isDir bool) bool {
	ignored := false
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		target := rel
		if r.baseDir != "" {
			prefix := r.baseDir + "/"
			if !strings.HasPrefix(rel, prefix) {
				continue
			}
			target = strings.TrimPrefix(rel, prefix)
		}
		if !r.anchored {
			target = path.Base(target)
		}
		if r.regex.MatchString(target) {
			ignored = !r.negated
		}
	}
	return ignored
}

func (m *ignoreMatcher) isExplicitlyUnignored(rel string, isDir bool) bool {
	matched := false
	negated := false
	for _, r := range m.rules {
		if r.dirOnly && !isDir {
			continue
		}
		target := rel
		if r.baseDir != "" {
			prefix := r.baseDir + "/"
			if !strings.HasPrefix(rel, prefix) {
				continue
			}
			target = strings.TrimPrefix(rel, prefix)
		}
		if !r.anchored {
			target = path.Base(target)
		}
		if r.regex.MatchString(target) {
			matched = true
			negated = r.negated
		}
	}
	return matched && negated
}

func isUnderIgnoredDir(rel string, ignoredDirs map[string]bool) bool {
	for dir := path.Dir(rel); dir != "." && dir != "" && dir != "/"; dir = path.Dir(dir) {
		if ignoredDirs[dir] {
			return true
		}
	}
	return false
}

func (m *ignoreMatcher) mayUnignoreUnder(dirRel string) bool {
	// Following gitignore semantics, an excluded directory cannot have files
	// re-included by an unrelated unanchored negation rule (e.g. `!.env.example`
	// at repo root must never force descending into `/data/` or `node_modules/`).
	// Only descend when a negation rule explicitly targets a path beneath dirRel
	// (e.g. `!build/keep.txt` or a recursive `**` negation scoped to dirRel).
	prefix := dirRel + "/"
	for _, r := range m.rules {
		if !r.negated {
			continue
		}
		if r.baseDir == dirRel || strings.HasPrefix(r.baseDir, prefix) {
			return true
		}
		if !r.anchored {
			continue
		}
		fullPat := r.rawPattern
		if r.baseDir != "" {
			fullPat = r.baseDir + "/" + fullPat
		}
		if strings.HasPrefix(fullPat, prefix) || strings.HasPrefix(fullPat, "**/") {
			return true
		}
	}
	return false
}

func loadDirGitignore(absRoot, relDir string, matcher *ignoreMatcher, loaded map[string]bool) error {
	if loaded[relDir] {
		return nil
	}
	loaded[relDir] = true

	var giPath string
	if relDir == "" {
		giPath = filepath.Join(absRoot, ".gitignore")
	} else {
		giPath = filepath.Join(absRoot, filepath.FromSlash(relDir), ".gitignore")
	}

	info, err := os.Lstat(giPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil
	}

	f, err := openFileNoFollow(giPath, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		matcher.addPattern(relDir, sc.Text())
	}
	return sc.Err()
}

func compileIgnoreRegex(pattern string) (*regexp.Regexp, error) {
	var sb strings.Builder
	sb.WriteString("^")
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				if i+2 < len(pattern) && pattern[i+2] == '/' {
					sb.WriteString("(?:.*/)?")
					i += 2
				} else {
					sb.WriteString(".*")
					i++
				}
			} else {
				sb.WriteString("[^/]*")
			}
		case '?':
			sb.WriteString("[^/]")
		case '[':
			end := strings.IndexByte(pattern[i+1:], ']')
			if end < 0 {
				sb.WriteString(`\[`)
				break
			}
			class := pattern[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			sb.WriteByte('[')
			sb.WriteString(class)
			sb.WriteByte(']')
			i += end + 1
		case '\\':
			if i+1 < len(pattern) {
				sb.WriteString(regexp.QuoteMeta(string(pattern[i+1])))
				i++
			} else {
				sb.WriteString(`\\`)
			}
		default:
			sb.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	sb.WriteString("$")
	return regexp.Compile(sb.String())
}
