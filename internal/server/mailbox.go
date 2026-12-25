package server

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/mailbox"
)

// MailboxTarget resolves an exact provisioned Codex name without probing or
// changing unrelated agents. The worker checks this adapter's health and busy
// state; ingress does not start services.
func (s *Server) MailboxTarget(ctx context.Context, name string) (bridge.MailboxAgent, error) {
	if s.instanceStore == nil || ctx.Err() != nil {
		return nil, errors.New("mailbox target unavailable")
	}
	instances, err := s.instanceStore.List()
	if err != nil {
		return nil, errors.New("mailbox target unavailable")
	}
	return mailboxInstanceTarget(instances, name)
}

func mailboxInstanceTarget(instances []instance.Instance, name string) (bridge.MailboxAgent, error) {
	if mailbox.IsRealtimeAgent(name) {
		return nil, errors.New("mailbox target unavailable")
	}
	for _, inst := range instances {
		if inst.Name == name && inst.Framework == adapter.FrameworkCodex &&
			(inst.Status == instance.StatusRunning || inst.Status == instance.StatusStarting) {
			workspace := inst.WorkspacePath
			if workspace == "" {
				workspace = filepath.Join(filepath.Dir(inst.ConfigPath), "workspace")
			}
			// Share the lifecycle/discovery identity so Stop reaches mailbox turns.
			id := adapter.CodexRuntimeID(inst.ID, inst.Name, inst.ConfigPath)
			a, err := adapter.NewCodexMailboxAdapter(id, inst.Name, inst.ConfigPath, workspace)
			if err != nil {
				return nil, err
			}
			return a, nil
		}
	}
	return nil, errors.New("mailbox target unavailable")
}
