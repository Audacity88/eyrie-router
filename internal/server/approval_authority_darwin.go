//go:build darwin && cgo

package server

/*
#cgo CFLAGS: -fobjc-arc -Wno-unused-command-line-argument
#cgo LDFLAGS: -framework Foundation -framework LocalAuthentication
#include <stdlib.h>
#include "approval_authority.h"
*/
import "C"

import (
	"context"
	"time"
	"unsafe"
)

func confirmNativeApproval(ctx context.Context, reason string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cReason := C.CString(reason)
	defer C.free(unsafe.Pointer(cReason))
	operation := C.eyrie_approval_auth_begin(cReason)
	if operation == nil {
		return errApprovalAuthority
	}
	defer C.eyrie_approval_auth_end(operation)
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		switch C.eyrie_approval_auth_result(operation) {
		case 1:
			return ctx.Err()
		case -1:
			return errApprovalAuthority
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return errApprovalAuthority
		case <-ticker.C:
		}
	}
}
