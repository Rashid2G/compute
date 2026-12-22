package image

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestEmbeddedRootfsScriptMatchesRepoScript(t *testing.T) {
	repoScript, err := os.ReadFile(filepath.Join("..", "..", "scripts", "build-rootfs-chroot.sh"))
	if err != nil {
		t.Fatalf("read scripts/build-rootfs-chroot.sh: %v", err)
	}
	if !bytes.Equal(embeddedBuildRootfsChrootScript, repoScript) {
		t.Fatalf("internal/image/assets/build-rootfs-chroot.sh differs from scripts/build-rootfs-chroot.sh; keep them in sync")
	}
}

func TestResolveRootfsBuilderScriptFallsBackToEmbedded(t *testing.T) {
	t.Setenv("COMPUTE_ROOTFS_BUILDER", "")
	path, cleanup, err := resolveRootfsBuilderScript(func() (string, error) {
		return "", os.ErrNotExist
	})
	if err != nil {
		t.Fatalf("resolveRootfsBuilderScript failed: %v", err)
	}
	if cleanup == nil {
		t.Fatalf("expected cleanup function for materialized embedded script")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat materialized script: %v", err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("expected materialized script to be executable, got mode %o", info.Mode().Perm())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read materialized script: %v", err)
	}
	if !bytes.Equal(got, embeddedBuildRootfsChrootScript) {
		t.Fatalf("materialized script content mismatch")
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected cleanup to remove %s, got err=%v", path, err)
	}
}
