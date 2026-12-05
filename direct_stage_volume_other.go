//go:build !linux && !darwin

package httpcache

import "os"

func sameDirectStageVolume(_, _ os.FileInfo) bool { return false }
