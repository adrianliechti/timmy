package cli

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func sizeSparseDisk(f *os.File, size int64) error {
	var bytesReturned uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_SPARSE,
		nil, 0, nil, 0, &bytesReturned, nil); err != nil {
		return err
	}
	return f.Truncate(size)
}

// allocated is how much of the drive the file at path takes: for a sparse
// file, less than its size.
func allocated(path string, info os.FileInfo) int64 {
	f, err := os.Open(path)
	if err != nil {
		return info.Size()
	}
	defer f.Close()
	// FILE_STANDARD_INFO
	var standard struct {
		AllocationSize, EndOfFile int64
		NumberOfLinks             uint32
		DeletePending, Directory  bool
	}
	if windows.GetFileInformationByHandleEx(windows.Handle(f.Fd()), windows.FileStandardInfo, (*byte)(unsafe.Pointer(&standard)), uint32(unsafe.Sizeof(standard))) != nil {
		return info.Size()
	}
	return standard.AllocationSize
}
