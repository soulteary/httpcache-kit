//go:build !darwin && !linux

package httpcache

import "io"

func openDirectStageDir(string) (string, io.Closer, error) {
	return "", nil, ErrDirectStageUnavailable
}

func sweepDirectStageDir(string) {}
