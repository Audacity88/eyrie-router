//go:build !darwin && !linux && !dragonfly && !freebsd && !netbsd && !openbsd

package project

import (
	"fmt"
	"runtime"
)

func (s *Store) lockWrite() (func(), error) {
	return nil, fmt.Errorf("project write coordination is unsupported on %s", runtime.GOOS)
}
