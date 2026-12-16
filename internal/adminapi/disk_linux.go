//go:build linux

package adminapi

import (
	"os"
	"syscall"
)

// diskInfo is the disk figure on the usage view.
type diskInfo struct {
	Path       string `json:"path"`
	UsedBytes  int64  `json:"used_bytes"`
	TotalBytes int64  `json:"total_bytes"`
}

// diskUsage asks the filesystem holding path how full it is, or nil when it
// cannot say. The conversions are explicit because the field widths differ
// between architectures (the 32-bit build included).
func diskUsage(path string) *diskInfo {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return nil
	}
	bsize := int64(st.Bsize)
	total := int64(st.Blocks) * bsize
	free := int64(st.Bfree) * bsize
	return &diskInfo{Path: path, UsedBytes: total - free, TotalBytes: total}
}

// sameFilesystem says whether two paths are on the same filesystem: they are when
// the device id the kernel reports for each is the same. nil means it could not
// be told (either path cannot be read), which is not the same as "no".
func sameFilesystem(a, b string) *bool {
	da, ok := deviceOf(a)
	if !ok {
		return nil
	}
	db, ok := deviceOf(b)
	if !ok {
		return nil
	}
	same := da == db
	return &same
}

func deviceOf(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true // the field's width differs between architectures
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
