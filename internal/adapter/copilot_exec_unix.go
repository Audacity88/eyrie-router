//go:build darwin || linux

package adapter

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// Only Copilot opts into this phase and waiter. phaseMu reserves the original,
// unreaped group leader until all group signals finish. A census alone cannot
// reserve a numeric PGID against reuse.
type copilotGraceOwner struct {
	workerOwner
	cmd         *exec.Cmd
	group       func() int
	grace       time.Duration
	phaseMu     sync.Mutex
	retired     bool
	identity    string
	identify    func(int) (string, error)
	waitExit    func() error // observes exit WITHOUT reaping the group leader
	releaseWait func()       // Linux lets its supervisor reap only after this call
	signal      func(int, syscall.Signal) error
	live        func() bool
}

func (o *copilotGraceOwner) Started() {
	if starter, ok := o.workerOwner.(workerStarter); ok {
		starter.Started()
	}
	if pid := o.group(); pid > 0 {
		o.identity, _ = o.identify(pid)
	}
}

// Wait is an opt-in owned-worker hook. Exit observation does not free the PID.
// ArmGrace and this final reap compete for the same lock, synchronously.
func (o *copilotGraceOwner) Wait() error {
	_ = o.waitExit()
	o.phaseMu.Lock()
	defer o.phaseMu.Unlock()
	o.retired = true
	if o.releaseWait != nil {
		o.releaseWait()
	}
	return o.cmd.Wait()
}

// ArmGrace runs while the handle's cancellation lock is still held, before
// scheduling asynchronous work. Exit cleanup cannot overtake an armed phase.
func (o *copilotGraceOwner) ArmGrace() func() error {
	o.phaseMu.Lock()
	return func() error {
		defer o.phaseMu.Unlock()
		return o.graceLocked()
	}
}

func (o *copilotGraceOwner) graceLocked() error {
	if o.retired {
		return nil
	}
	pgid := o.group()
	if pgid <= 0 || pgid == syscall.Getpgrp() || o.identity == "" {
		return errors.New("copilot: group identity unavailable")
	}
	signal := func(s syscall.Signal) error {
		identity, err := o.identify(pgid)
		if err != nil || identity != o.identity {
			return errors.New("copilot: group identity changed")
		}
		if err := o.signal(-pgid, s); err != nil && !errors.Is(err, syscall.ESRCH) {
			return errors.New("copilot: group signal failed")
		}
		return nil
	}
	if err := signal(syscall.SIGTERM); err != nil {
		return err
	}
	deadline := time.Now().Add(o.grace)
	// Include detached descendants. Zombies retain identity but do not need KILL.
	for o.live() && time.Now().Before(deadline) {
		time.Sleep(min(10*time.Millisecond, time.Until(deadline)))
	}
	if o.live() {
		return signal(syscall.SIGKILL)
	}
	return nil
}

func (o *copilotGraceOwner) Stop() error {
	o.phaseMu.Lock()
	defer o.phaseMu.Unlock()
	return o.workerOwner.Stop()
}
func (o *copilotGraceOwner) ConfirmExit() (workerExit, string) {
	o.phaseMu.Lock()
	defer o.phaseMu.Unlock()
	return o.workerOwner.ConfirmExit()
}
func (o *copilotGraceOwner) ExitConfirmed() bool {
	if proof, ok := o.workerOwner.(interface{ ExitConfirmed() bool }); ok {
		return proof.ExitConfirmed()
	}
	// Reaping a Linux supervisor is not proof that its descendants were reaped.
	// Preserve the shared owner's report, including failure to obtain a report.
	_, containment := o.workerOwner.ConfirmExit()
	return containment == workerContained
}

func copilotTreeLive(tree *workerProcessTree) bool {
	tree.mu.Lock()
	defer tree.mu.Unlock()
	processes, err := tree.snapshot(tree.runID)
	owned := tree.discover(processes)
	for _, p := range processes {
		if owned[p.PID] && !p.Zombie && !p.IdentityDisproved {
			return true
		}
	}
	return err != nil // an incomplete census cannot shorten grace
}
