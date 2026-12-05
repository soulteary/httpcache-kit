//go:build linux || darwin

package httpcache

import (
	"os"
	"syscall"
)

func sameDirectStageVolume(a, b os.FileInfo) bool {
	left, aOK := a.Sys().(*syscall.Stat_t)
	right, bOK := b.Sys().(*syscall.Stat_t)
	return aOK && bOK && left.Dev == right.Dev
}
