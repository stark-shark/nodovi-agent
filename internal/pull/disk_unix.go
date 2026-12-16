//go:build !windows

package pull

import "golang.org/x/sys/unix"

// Free reports the bytes available to this user on dir's disk.
func Free(dir string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}
