//go:build !darwin || !cgo

package server

import "context"

// Platforms without an installed native authority fail closed.
func confirmNativeApproval(context.Context, string) error { return errApprovalAuthority }
