package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestCodexTargetSessionRequiresExistingNativeBinding(t *testing.T) {
	a := &CodexAdapter{cfg: codexConfig{ThreadID: "default-thread", Threads: map[string]string{"project-session": "project-thread"}}}
	before := a.currentConfig()
	for _, tc := range []struct {
		session, thread string
		ok              bool
	}{
		{"project-session", "project-thread", true},
		{"default", "default-thread", true},
		{"", "default-thread", true},
		{"project-session", "other-thread", false},
		{"unknown-session", "project-thread", false},
		{"project-session", "", false},
	} {
		if err := a.CheckTargetSession(tc.session, tc.thread); (err == nil) != tc.ok {
			t.Fatalf("%s: %v", tc.session, err)
		}
	}
	if !reflect.DeepEqual(before, a.currentConfig()) {
		t.Fatal("target verification migrated runtime state")
	}
}

func TestCodexBoundDispatchReloadRefusesDrift(t *testing.T) {
	for _, change := range []string{"reset", "remap", "model", "missing model", "missing config", "invalid config", "wrong session"} {
		t.Run(change, func(t *testing.T) {
			a, log := newContextFixtureAdapter(t)
			if err := a.updateConfig(func(cfg *codexConfig) {
				cfg.Model = "gpt-5.4"
				cfg.Threads = map[string]string{"project": "pinned-thread"}
			}); err != nil {
				t.Fatal(err)
			}
			// Simulate the server's cached preflight, then another adapter's
			// reset or an external config edit before session reservation.
			status, err := a.Status(context.Background())
			if err != nil || status.Model != "gpt-5.4" || a.CheckTargetSession("project", "pinned-thread") != nil {
				t.Fatal("preflight did not match")
			}
			cfg := a.currentConfig()
			switch change {
			case "reset":
				other := NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
				if err := other.ResetSession(context.Background(), "project"); err != nil {
					t.Fatal(err)
				}
			case "remap":
				cfg.Threads["project"] = "other-thread"
			case "model":
				cfg.Model = "other-model"
			case "missing model":
				cfg.Model = "" // Legacy default would match the pinned model.
			case "missing config":
				if err := os.Remove(a.configPath); err != nil {
					t.Fatal(err)
				}
			case "invalid config":
				if err := os.WriteFile(a.configPath, []byte("invalid JSON"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if change == "remap" || change == "model" || change == "missing model" {
				data, err := json.Marshal(cfg)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(a.configPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			ctx := WithCodexTargetBinding(context.Background(), CodexTargetBinding{
				SessionKey: "project", ThreadID: "pinned-thread", ConfigModel: "model-alias", Model: "gpt-5.4",
			})
			session := "project"
			if change == "wrong session" {
				session = "other"
			}
			stream, err := a.StreamMessage(ctx, "bound task", session)
			if stream != nil || !errors.Is(err, ErrCodexTargetChanged) {
				t.Fatalf("stream=%v error=%v", stream, err)
			}
			if len(contextFixtureCalls(t, log)) != 0 {
				t.Fatal("drift launched an app server")
			}
			if a.activeRun(session) != nil {
				t.Fatal("refused dispatch retained the reservation")
			}
		})
	}
}

func TestCodexBoundDispatchUsesPinnedLaunchSnapshot(t *testing.T) {
	for _, entry := range []string{"stream", "context", "send", "mailbox"} {
		t.Run(entry, func(t *testing.T) {
			a, log := newContextFixtureAdapter(t)
			if err := a.updateConfig(func(cfg *codexConfig) {
				cfg.Model = "model-alias"
				cfg.ThreadID = "legacy-thread"
				cfg.Threads = map[string]string{"default": "pinned-thread"}
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ctx = WithCodexTargetBinding(ctx, CodexTargetBinding{
				SessionKey: "default", ThreadID: "pinned-thread", ConfigModel: "model-alias", Model: "exact-model",
			})
			var stream <-chan ChatEvent
			var err error
			switch entry {
			case "stream":
				stream, err = a.StreamMessage(ctx, "DELTA", "")
			case "context":
				stream, err = a.StreamMessageContext(ctx, ContextMessage{Delta: "DELTA", Full: "FULL"}, "default")
			case "send":
				_, err = a.SendMessage(ctx, "DELTA", "default")
			case "mailbox":
				stream, err = a.StreamMailboxMessage(ctx, "DELTA", "default")
			}
			if err != nil {
				t.Fatal(err)
			}
			if stream != nil {
				for range stream {
				}
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			resumes, turns := 0, 0
			for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
				var call struct {
					Method string
					Params struct {
						ThreadID string `json:"threadId"`
						Model    string
					}
				}
				if err := json.Unmarshal(line, &call); err != nil {
					t.Fatal(err)
				}
				switch call.Method {
				case "thread/start":
					t.Fatal("bound dispatch started a new thread")
				case "thread/resume":
					resumes++
					if call.Params.ThreadID != "pinned-thread" {
						t.Fatal("wrong resumed thread")
					}
				case "turn/start":
					turns++
					if call.Params.ThreadID != "pinned-thread" || call.Params.Model != "model-alias" {
						t.Fatal("wrong turn target")
					}
				}
			}
			if resumes != 1 || turns != 1 {
				t.Fatalf("resumes=%d turns=%d", resumes, turns)
			}
		})
	}
}

func TestCodexBoundDispatchRefusesThreadAddedToEmptyBinding(t *testing.T) {
	for _, session := range []string{"", "default", "project"} {
		for _, entry := range []string{"stream", "context", "send", "mailbox"} {
			t.Run(session+"/"+entry, func(t *testing.T) {
				a, log := newContextFixtureAdapter(t)
				if err := a.updateConfig(func(cfg *codexConfig) {
					cfg.Model = "exact-model"
					cfg.ThreadID = ""
					cfg.Threads = nil
				}); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				ctx = WithCodexTargetBinding(ctx, CodexTargetBinding{
					SessionKey: session, Model: "exact-model",
				})
				// Another adapter saves a thread after the caller bound a fresh session.
				other := NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
				if err := other.updateConfig(func(cfg *codexConfig) {
					if session == "" {
						cfg.ThreadID = "added-thread"
					} else {
						cfg.Threads = map[string]string{session: "added-thread"}
					}
				}); err != nil {
					t.Fatal(err)
				}
				var stream <-chan ChatEvent
				var err error
				switch entry {
				case "stream":
					stream, err = a.StreamMessage(ctx, "task", session)
				case "context":
					stream, err = a.StreamMessageContext(ctx, ContextMessage{Delta: "task", Full: "brief"}, session)
				case "send":
					_, err = a.SendMessage(ctx, "task", session)
				case "mailbox":
					stream, err = a.StreamMailboxMessage(ctx, "task", session)
				}
				if stream != nil || !errors.Is(err, ErrCodexTargetChanged) {
					t.Fatalf("stream=%v error=%v", stream, err)
				}
				if len(contextFixtureCalls(t, log)) != 0 || a.activeRun(session) != nil {
					t.Fatal("thread drift launched a process or retained its reservation")
				}
			})
		}
	}
}

func TestCodexMailboxReloadRequiresPersistedConfig(t *testing.T) {
	a, log := newContextFixtureAdapter(t)
	mailbox, err := NewCodexMailboxAdapter(a.id, a.name, a.configPath, a.workspacePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(a.configPath); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := mailbox.StreamMailboxAttempt(ctx, "queued task", "mailbox", "missing-config")
	if stream != nil || !errors.Is(err, ErrMailboxNotAccepted) {
		t.Fatalf("stream=%v error=%v", stream, err)
	}
	if len(contextFixtureCalls(t, log)) != 0 || mailbox.activeRun("mailbox") != nil {
		t.Fatal("missing mailbox config launched a process or retained its reservation")
	}
	state, err := mailbox.MailboxAttemptStatus(ctx, "missing-config")
	if err != nil || state != "failed" {
		t.Fatalf("mailbox outcome=%s error=%v", state, err)
	}
}

func TestCodexBoundDispatchAllowsUnpinnedSession(t *testing.T) {
	for _, session := range []string{"", "default", "project"} {
		for _, initial := range []string{"fresh", "existing", "legacy"} {
			if initial == "legacy" && session == "project" {
				continue // The legacy thread belongs only to the default session.
			}
			for _, entry := range []string{"stream", "context", "send", "mailbox"} {
				for _, rediscover := range []bool{false, true} {
					name := session + "/" + initial + "/" + entry
					if rediscover {
						name += "/rediscover"
					}
					t.Run(name, func(t *testing.T) {
						a, log := newContextFixtureAdapter(t)
						if err := a.updateConfig(func(cfg *codexConfig) {
							cfg.Model = "exact-model"
							cfg.ThreadID = ""
							cfg.Threads = nil
							if initial == "existing" {
								cfg.Threads = map[string]string{codexSessionKey(session): "existing-thread"}
							} else if initial == "legacy" {
								cfg.ThreadID = "existing-thread"
							}
						}); err != nil {
							t.Fatal(err)
						}
						ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
						defer cancel()
						// The project binding remains unpinned on both sends.
						ctx = WithCodexTargetBinding(ctx, CodexTargetBinding{SessionKey: session, Model: "exact-model"})
						thread := ""
						for turn := 0; turn < 2; turn++ {
							if turn == 1 && rediscover {
								a = NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
							}
							var stream <-chan ChatEvent
							var err error
							switch entry {
							case "stream":
								stream, err = a.StreamMessage(ctx, "task", session)
							case "context":
								stream, err = a.StreamMessageContext(ctx, ContextMessage{Delta: "task", Full: "brief"}, session)
							case "send":
								_, err = a.SendMessage(ctx, "task", session)
							case "mailbox":
								stream, err = a.StreamMailboxMessage(ctx, "task", session)
							}
							if err != nil {
								t.Fatalf("turn %d: %v", turn+1, err)
							}
							if stream != nil {
								terminal := ""
								for event := range stream {
									terminal = event.Type
									if event.Type == "error" {
										t.Fatal(event.Error)
									}
								}
								if terminal != "done" {
									t.Fatalf("turn %d terminal=%s", turn+1, terminal)
								}
							}
							saved := codexConfigThread(a.currentConfig(), session)
							if saved == "" || (turn == 1 && saved != thread) || a.activeRun(session) != nil {
								t.Fatal("completed turn lost its thread identity or retained its slot")
							}
							thread = saved
						}
						data, err := os.ReadFile(log)
						if err != nil {
							t.Fatal(err)
						}
						starts, resumes, turns := 0, 0, 0
						for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
							var call struct {
								Method string
								Params struct {
									ThreadID string `json:"threadId"`
									Model    string
								}
							}
							if err := json.Unmarshal(line, &call); err != nil {
								t.Fatal(err)
							}
							switch call.Method {
							case "thread/start":
								starts++
							case "thread/resume":
								resumes++
								if call.Params.ThreadID != thread {
									t.Fatal("resumed another thread")
								}
							case "turn/start":
								turns++
								if call.Params.ThreadID != thread || call.Params.Model != "exact-model" {
									t.Fatal("wrong turn target")
								}
							}
						}
						wantStarts := 0
						if initial == "fresh" {
							wantStarts = 1
						}
						if starts != wantStarts || resumes != 2-wantStarts || turns != 2 {
							t.Fatalf("starts=%d resumes=%d turns=%d", starts, resumes, turns)
						}
					})
				}
			}
		}
	}
}

func TestCodexUnpinnedDispatchRefusesThreadDrift(t *testing.T) {
	for _, session := range []string{"", "default", "project"} {
		for _, change := range []string{"reset", "remap"} {
			t.Run(session+"/"+change, func(t *testing.T) {
				a, log := newContextFixtureAdapter(t)
				if err := a.updateConfig(func(cfg *codexConfig) {
					cfg.Model = "exact-model"
					cfg.Threads = map[string]string{codexSessionKey(session): "existing-thread"}
				}); err != nil {
					t.Fatal(err)
				}
				ctx := WithCodexTargetBinding(context.Background(), CodexTargetBinding{SessionKey: session, Model: "exact-model"})
				other := NewCodexAdapter(a.id, a.name, a.configPath, a.workspacePath)
				if change == "reset" {
					if err := other.ResetSession(ctx, session); err != nil {
						t.Fatal(err)
					}
				} else if err := other.updateConfig(func(cfg *codexConfig) {
					cfg.Threads[codexSessionKey(session)] = "other-thread"
				}); err != nil {
					t.Fatal(err)
				}
				stream, err := a.StreamMessage(ctx, "task", session)
				if stream != nil || !errors.Is(err, ErrCodexTargetChanged) {
					t.Fatalf("stream=%v error=%v", stream, err)
				}
				if len(contextFixtureCalls(t, log)) != 0 || a.activeRun(session) != nil {
					t.Fatal("thread drift launched a process or retained its slot")
				}
			})
		}
	}
}
