//go:build !windows

package cli

import (
	"os"
	"syscall"
)

func sizeSparseDisk(f *os.File, size int64) error {
	return f.Truncate(size)
}

// allocated is how much of the drive the file at path takes: for a sparse
// file, less than its size.
func allocated(path string, info os.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Blocks * 512
	}
	return info.Size()
}
