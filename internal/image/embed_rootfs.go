package image

import _ "embed"

// embeddedBuildRootfsChrootScript embeds scripts/build-rootfs-chroot.sh so
// standalone binaries (such as connect-first compute-worker nodes without a
// source checkout) can bootstrap the Ubuntu 24.04 Firecracker rootfs via
// `compute node setup --base-images`.
//
//go:embed assets/build-rootfs-chroot.sh
var embeddedBuildRootfsChrootScript []byte
