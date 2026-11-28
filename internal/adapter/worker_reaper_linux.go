package adapter

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func workerProcessIdentity(pid int) (string, error) {
	p, err := workerProcessInfo(pid)
	return p.Identity, err
}
func workerProcessInfo(pid int) (workerProcess, error) {
	return linuxWorkerProcess(pid)
}
func linuxWorkerProcess(pid int) (workerProcess, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return workerProcess{}, err
	}
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return workerProcess{}, errors.New("invalid worker process identity")
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 {
		return workerProcess{}, errors.New("invalid worker process identity")
	}
	ppid, _ := strconv.Atoi(fields[1])
	pgid, _ := strconv.Atoi(fields[2])
	return workerProcess{PID: pid, PPID: ppid, PGID: pgid, Identity: fields[19], Zombie: fields[0] == "Z"}, nil
}
func workerProcessSnapshot(runID string) ([]workerProcess, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var processes []workerProcess
	var inventoryErr error
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, err := linuxWorkerProcess(pid)
		if err != nil {
			if !os.IsNotExist(err) {
				inventoryErr = errors.Join(inventoryErr, errors.New("worker identity census incomplete"))
			}
			continue
		}
		// Only same-user environments can carry our ownership marker.
		info, err := os.Stat(filepath.Join("/proc", entry.Name()))
		if err != nil {
			continue
		}
		if sameWorkerUID(info) && !p.Zombie {
			data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "environ"))
			if runID != "" && err != nil && !os.IsNotExist(err) {
				inventoryErr = errors.Join(inventoryErr, errors.New("worker marker inventory unavailable"))
			}
			for _, value := range bytes.Split(data, []byte{0}) {
				if bytes.HasPrefix(value, []byte(workerRunEnv+"=")) {
					p.RunID = string(value[len(workerRunEnv)+1:])
					p.Tagged = p.RunID != "" && (runID == "" || p.RunID == runID)
				}
			}
		}
		processes = append(processes, p)
	}
	return processes, inventoryErr
}

func sameWorkerUID(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Getuid()
}
