package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const workerRunEnv = "EYRIE_CODEX_WORKER_RUN_ID"

type copilotFakeConfig struct {
	Mode, Stream, Version, Help, Token string
	GHExit, SecurityExit               int
}
type copilotSpawn struct{ Args, Env []string }
type copilotPID struct {
	PID, PGID int
	RunID     string
}

func main() { os.Exit(copilotFakeMain()) }

func copilotFakeMain() int {
	data, _ := os.ReadFile("fake.json")
	var cfg copilotFakeConfig
	_ = json.Unmarshal(data, &cfg)
	name := filepath.Base(os.Args[0])
	args := os.Args[1:]
	if len(args) == 1 && strings.HasPrefix(args[0], "fixture-role=") {
		role := strings.TrimPrefix(args[0], "fixture-role=")
		if strings.HasPrefix(role, "probe-") {
			return copilotFakeProbeTree(role)
		}
		copilotFakePID(role)
		if role == "parent" {
			for _, child := range []string{"group-term", "detached", "ignore"} {
				cmd := exec.Command(os.Args[0], "fixture-role="+child)
				cmd.Env = os.Environ()
				if child == "detached" {
					cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
				}
				if cmd.Start() != nil {
					return 95
				}
				go cmd.Wait()
			}
		}
		if role == "ignore" || role == "detached" {
			signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
			_ = os.WriteFile(role+".ready", nil, 0600)
			for {
				time.Sleep(time.Hour)
			}
		}
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
		_ = os.WriteFile(role+".ready", nil, 0600)
		<-ch
		_ = os.WriteFile(role+".term", nil, 0600)
		return 0
	}
	file, err := os.OpenFile("spawns.jsonl", os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return 94
	}
	_ = json.NewEncoder(file).Encode(copilotSpawn{Args: args, Env: os.Environ()})
	_ = file.Close()
	if cfg.Mode == "probe-tree="+name || len(args) == 1 && cfg.Mode == "probe-tree="+args[0] {
		return copilotFakeProbeTree("probe-root")
	}
	if name == "gh-fake" || name == "security-fake" {
		fmt.Fprintln(os.Stdout, cfg.Token)
		fmt.Fprintln(os.Stderr, cfg.Token)
		if cfg.Mode == "auth-hang" {
			for {
				time.Sleep(time.Hour)
			}
		}
		if name == "gh-fake" {
			return cfg.GHExit
		}
		return cfg.SecurityExit
	}
	if slices.Equal(args, []string{"--version"}) {
		if cfg.Mode == "probe-hang" {
			for {
				time.Sleep(time.Hour)
			}
		}
		fmt.Println(cfg.Version)
		return 0
	}
	if slices.Equal(args, []string{"--help"}) {
		fmt.Println(cfg.Help)
		return 0
	}
	for _, required := range []string{"-p", "--no-ask-user", "--output-format", "json", "--disable-builtin-mcps", "--no-auto-update", "--no-custom-instructions", "--model", "--deny-tool=shell(git push)", "--deny-tool=shell(gh:*)"} {
		if !slices.Contains(args, required) {
			return 93
		}
	}
	if i := slices.Index(args, "--model"); i+1 >= len(args) || args[i+1] != "claude-haiku-4.5" {
		return 92
	}
	stdin := make(chan error, 1)
	go func() { var b [1]byte; _, err := os.Stdin.Read(b[:]); stdin <- err }()
	select {
	case err := <-stdin:
		if err != io.EOF {
			return 91
		}
	case <-time.After(time.Second):
		return 90
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)
	if cfg.Mode == "ignore" {
		signal.Ignore(syscall.SIGTERM, syscall.SIGINT)
	}
	if cfg.Mode == "tree" || cfg.Mode == "tree-exit-trigger" {
		cmd := exec.Command(os.Args[0], "fixture-role=parent")
		cmd.Env = os.Environ()
		if cmd.Start() != nil {
			return 89
		}
		go cmd.Wait()
	}
	copilotFakePID("root")
	fmt.Println(`{"type":"model.call_start","data":{"model":"claude-haiku-4.5"}}`)
	_ = os.WriteFile("root.ready", nil, 0600)
	switch cfg.Mode {
	case "term", "tree", "tree-exit-trigger":
		if cfg.Mode == "tree-exit-trigger" {
			for {
				if _, err := os.Stat("root.exit"); err == nil {
					break
				}
				time.Sleep(time.Millisecond)
			}
		} else {
			<-ch
		}
		_ = os.WriteFile("root.term", nil, 0600)
		fmt.Println(`{"type":"result","sessionId":"fixture-session","exitCode":0}`)
		return 0
	case "ignore":
		for {
			time.Sleep(time.Hour)
		}
	default:
		fmt.Print(cfg.Stream)
		return 0
	}
}

func copilotFakeProbeTree(role string) int {
	copilotFakePID(role)
	if role != "probe-grandchild" {
		next := "probe-child"
		if role == "probe-child" {
			next = "probe-grandchild"
		}
		cmd := exec.Command(os.Args[0], "fixture-role="+next)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if cmd.Start() != nil {
			return 88
		}
		go cmd.Wait()
	}
	// Bound the fixture's lifetime even if a failed test cannot clean it up.
	time.Sleep(30 * time.Second)
	return 0
}

func copilotFakePID(role string) {
	data, _ := json.Marshal(copilotPID{PID: os.Getpid(), PGID: syscall.Getpgrp(), RunID: os.Getenv(workerRunEnv)})
	_ = os.WriteFile(role+".pid", data, 0600)
}
