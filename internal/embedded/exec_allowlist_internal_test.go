//go:build darwin || linux

package embedded

// The tests written before the Round 15 program allowlist (refuseUnlisted)
// name stand-in programs to check the path, flag and kind rules. Allow
// those names here, for every role and with any pure flag, so the tests
// keep checking those rules; the allowlist itself is tested in
// exec_round15c_test.go and exec_round15d_test.go.
func init() {
	for _, n := range []string{"x.sh", "oktool", "ok", "px", "ask pass", "mypager", "myeditor", "myed", "pg.sh", "git-credential-x", "git-credential-oktool", "git-remote-ok"} {
		programSpecs[n] = programSpec{roles: allRoles, anyFlags: true}
	}
}
