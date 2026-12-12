//go:build !windows

package platform

import "golang.org/x/sys/unix"

// DiskAvailBytes reports the bytes available to an unprivileged caller on the
// filesystem holding path (statfs f_bavail × f_bsize — the root-reserved
// blocks are deliberately excluded, since the daemon does not run as root).
// Callers gate disk-hungry maintenance (the store VACUUM needs up to a full
// temporary copy of the database) on this number.
func DiskAvailBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}

// DiskUsageBytes reports the size of the filesystem holding path and the bytes
// available to an unprivileged caller on it (statfs f_blocks × f_bsize and
// f_bavail × f_bsize). Health uses both: its low-disk threshold is a share of
// the volume, with an absolute floor.
func DiskUsageBytes(path string) (total, avail uint64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return uint64(st.Blocks) * uint64(st.Bsize), uint64(st.Bavail) * uint64(st.Bsize), nil
}
