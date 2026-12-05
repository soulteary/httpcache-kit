//go:build !darwin && !linux

package httpcache

import "os"

func openDirectStageDir(string) (string, *directStageDirectory, error) {
	return "", nil, ErrDirectStageUnavailable
}

type directStageDirectory struct{ *os.File }

func (*directStageDirectory) create() (*os.File, error) { return nil, ErrDirectStageUnavailable }
func (*directStageDirectory) open(string, int) (*os.File, error) {
	return nil, ErrDirectStageUnavailable
}
func (*directStageDirectory) discard(string, *os.File) error { return ErrDirectStageUnavailable }
func (*directStageDirectory) publish(string, string, os.FileInfo) error {
	return ErrDirectStageUnavailable
}

func sweepDirectStageDir(string) {}
