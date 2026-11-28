package manager

import (
	"bytes"
	"fmt"
	"os"
)

func legacyProcessIdentity(pid int) (legacyZeroClawProcessInfo, error) {
	var info legacyZeroClawProcessInfo
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return info, err
	}
	if len(data) == 0 {
		return info, nil // An exited process can remain as a zombie.
	}
	parts := bytes.Split(bytes.TrimSuffix(data, []byte{0}), []byte{0})
	argv := make([]string, len(parts))
	for i, part := range parts {
		argv[i] = string(part)
	}
	info.argv = argv
	env, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return legacyZeroClawProcessInfo{}, err
	}
	info.readSelectors(env)
	return info, nil
}

func (p legacyZeroClawProcessInfo) defaultConfigDir() (string, error) {
	return p.homeConfigDir()
}
