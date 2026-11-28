package config

import "testing"

func TestFRUNReleaseFixVersionString(t *testing.T) {
	oldVersion, oldCommit := Version, Commit
	t.Cleanup(func() { Version, Commit = oldVersion, oldCommit })
	Version = "0.2.1"
	for _, tc := range []struct{ commit, want string }{
		{"abc1234", "0.2.1 (abc1234)"},
		{"", "0.2.1 (unknown)"},
	} {
		Commit = tc.commit
		if got := VersionString(); got != tc.want {
			t.Errorf("Commit=%q: got %q, want %q", tc.commit, got, tc.want)
		}
	}
}
