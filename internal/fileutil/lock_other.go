//go:build !darwin && !linux && !dragonfly && !freebsd && !netbsd && !openbsd

package fileutil

import (
	"context"
	"fmt"
	"runtime"
)

func LockFile(ctx context.Context, path string) (func(), error) {
	return nil, fmt.Errorf("operation coordination is unsupported on %s", runtime.GOOS)
}
