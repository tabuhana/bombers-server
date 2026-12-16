//go:build !linux

package adminapi

import "os"

// diskInfo mirrors the Linux type so the rest of the package compiles anywhere
// (the server is developed on Windows). Nobody runs it here, so there is no disk
// figure: diskUsage answers nil and the usage view reports `disk: null`.
type diskInfo struct {
	Path       string `json:"path"`
	UsedBytes  int64  `json:"used_bytes"`
	TotalBytes int64  `json:"total_bytes"`
}

func diskUsage(string) *diskInfo { return nil }

// sameFilesystem cannot be told off Linux, so it never says.
func sameFilesystem(string, string) *bool { return nil }

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
