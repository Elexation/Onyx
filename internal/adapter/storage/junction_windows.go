//go:build windows

package storage

import (
	"os"

	"golang.org/x/sys/windows"
)

// CopyJunction recreates the junction src at dst, pointing at the same folder
func CopyJunction(src, dst string) error {
	buf := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var n uint32
	err := withReparsePoint(src, 0, func(h windows.Handle) error {
		return windows.DeviceIoControl(h, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &buf[0], uint32(len(buf)), &n, nil)
	})
	if err != nil {
		return err
	}
	if err := os.Mkdir(dst, 0755); err != nil {
		return err
	}
	err = withReparsePoint(dst, windows.GENERIC_WRITE, func(h windows.Handle) error {
		return windows.DeviceIoControl(h, windows.FSCTL_SET_REPARSE_POINT, &buf[0], n, nil, 0, &n, nil)
	})
	if err != nil {
		os.Remove(dst)
	}
	return err
}

// withReparsePoint opens the junction itself, not its target
func withReparsePoint(p string, access uint32, fn func(windows.Handle) error) error {
	name, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return fn(h)
}
