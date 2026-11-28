package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/approvals"
	"github.com/Audacity88/eyrie-router/internal/harness"
	"github.com/Audacity88/eyrie-router/internal/picker"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func pickerWorkerFixture(t *testing.T) (*Server, string, pickerWorkerSelection, *time.Time, string) {
	t.Helper()
	requireWorkerContainment(t)
	return pickerWorkerFixtureState(t)
}

// Request and refusal checks use only persisted fixture state. Containment
// inventory is required by the wrapper above only when a test launches work.
func pickerWorkerFixtureState(t *testing.T) (*Server, string, pickerWorkerSelection, *time.Time, string) {
	t.Helper()
	s, dir, _ := workerServerFixtureState(t)
	var err error
	var credential string
	s.pickerDecisionSession, credential, err = newPickerDecisionSession()
	if err != nil {
		t.Fatal("fixture decision session unavailable")
	}
	s.pickerDecisionSession.origin = "http://127.0.0.1:7200"
	now := time.Now()
	store, err := approvals.Open(filepath.Join(dir, "approvals", "picker.db"), approvals.Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s.pickerApprovals = store
	s.projectStore, err = project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.projectStore.Create(project.CreateRequest{Name: "Fixture project"})
	if err != nil {
		t.Fatal(err)
	}
	instances, _ := s.instanceStore.List()
	inst := instances[0]
	inst.ProjectID = p.ID
	if err := s.instanceStore.Save(inst); err != nil {
		t.Fatal(err)
	}
	machineID, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	b := project.TargetBinding{AgentID: "worker", DisplayName: "Fixture worker", MachineID: machineID, Runtime: "codex",
		RuntimeInstanceID: inst.ID, RuntimeAlias: inst.Name, NativeSessionID: "fixture-session", ProjectID: p.ID,
		Role: "worker", Origin: "managed", OfferingID: "fixture-model@codex-cli", ConfigModel: "fixture-model",
		ModelMapping: project.ModelMapping{State: "mapped", Model: "fixture-model"}}
	if _, err := s.projectStore.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, []project.CatalogOffering{{ID: b.OfferingID, Runtime: "codex", Model: "fixture-model"}}); err != nil {
		t.Fatal(err)
	}
	offering := picker.Offering{ID: b.OfferingID, Model: picker.Model{ID: "fixture-model", Name: "Fixture model"},
		Harness: picker.Harness{ID: "codex-cli", Name: "Codex CLI", Kind: "cli"}, Surface: "cli", Privacy: "cloud",
		Dispatch: &picker.Dispatch{Mode: "eyrie", Adapter: "codex"}}
	cat, _ := json.Marshal(picker.Catalog{Updated: "2026-10-10", Offerings: []picker.Offering{offering}})
	if err := os.WriteFile(filepath.Join(dir, "catalog.stub.json"), cat, 0o600); err != nil {
		t.Fatal(err)
	}
	old := pickerEngine
	pickerEngine = func() (*picker.Engine, error) { return &picker.Engine{DataDir: dir}, nil }
	t.Cleanup(func() { pickerEngine = old })
	// Instrument the local fixture launcher. Requests must never execute it.
	body := filepath.Join(dir, "fake-codex")
	script, err := os.ReadFile(body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(script), "#!/bin/sh\n") != 1 {
		t.Fatal("fixture invocation logging target unavailable")
	}
	script = []byte(strings.Replace(string(script), "#!/bin/sh\n", "#!/bin/sh\nprintf '%s\\n' invoked >> \"$(dirname \"$0\")/invocations\"\n", 1))
	if err := os.WriteFile(body, script, 0o700); err != nil {
		t.Fatal(err)
	}
	return s, dir, pickerWorkerSelection{ProjectID: p.ID, AgentID: b.AgentID, OfferingID: b.OfferingID, Harness: "codex-exec",
		Model: "fixture-model", TimeoutSeconds: 120, Worker: codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt", Prompt: "Read this fixture"}}, &now, credential
}

type pickerWorkerPreview struct {
	ApprovalID  string            `json:"approval_id"`
	PayloadHash string            `json:"payload_hash"`
	Scope       pickerWorkerScope `json:"scope"`
}

func pickerWorkerCall(s *Server, route string, body any, credentials ...string) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7200"+route, strings.NewReader(string(data)))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "http://127.0.0.1:7200")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, credential := range credentials {
		if credential != "" {
			r.Header.Set(pickerDecisionHeader, credential)
		}
	}
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, r)
	return w
}

func pickerWorkerRequest(t *testing.T, s *Server, sel pickerWorkerSelection) pickerWorkerPreview {
	t.Helper()
	w := pickerWorkerCall(s, "/api/picker/workers/request", sel)
	if w.Code != http.StatusCreated {
		t.Fatalf("request = %d %s", w.Code, w.Body)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["typed"]; ok || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("request supplied approval authority or was cacheable")
	}
	var p pickerWorkerPreview
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func pickerWorkerDecision(p pickerWorkerPreview) map[string]any {
	return map[string]any{"selection": p.Scope.Selection, "approval_id": p.ApprovalID, "payload_hash": p.PayloadHash, "decision": "approve", "typed": "approve " + p.ApprovalID}
}

func assertPickerNoProcess(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, "invocations")); !os.IsNotExist(err) {
		t.Fatalf("CLI invoked before valid approval: %v", err)
	}
}

func TestProbePickerBoundWorkerLaunchesWithoutApproval(t *testing.T) {
	s, dir, sel, _, _ := pickerWorkerFixtureState(t)
	p := pickerWorkerRequest(t, s, sel)
	data, _ := json.Marshal(p.Scope.Selection.Worker)
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost,
		"/api/agents/fixture/workers/read-only", strings.NewReader(string(data))))
	if w.Code != http.StatusForbidden {
		t.Fatalf("unapproved bound worker = %d %s", w.Code, w.Body)
	}
	assertPickerNoProcess(t, dir)
	approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
		t.Fatal("refused dispatch consumed approval or registered an attempt")
	}
}

func TestProbePickerAliasInstanceBypassesScopedApproval(t *testing.T) {
	for _, kind := range []string{"same path", "symlink", "hard link", "copied config", "project only", "binding only", "inactive binding", "stale config binding", "stale copied config binding", "unavailable bound config"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, _ := pickerWorkerFixtureState(t)
			// Persist the binding's config so these cases exercise physical
			// runtime alias detection rather than pathless-binding refusal.
			p, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			p.TargetBindings[0].ConfigPath = filepath.Join(dir, "config.json")
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			preview := pickerWorkerRequest(t, s, sel)
			inst, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			inst.ID, inst.Name, inst.ProjectID = "alias", "alias", ""
			if kind == "symlink" {
				link := filepath.Join(dir, "config-link.json")
				if err := os.Symlink(inst.ConfigPath, link); err != nil {
					t.Fatal(err)
				}
				inst.ConfigPath = link
				inst.WorkspacePath = filepath.Join(dir, "workspace")
			}
			if kind == "hard link" {
				link := filepath.Join(dir, "config-hard-link.json")
				if err := os.Link(inst.ConfigPath, link); err != nil {
					t.Fatal(err)
				}
				inst.ConfigPath = link
			}
			if kind == "copied config" || kind == "stale copied config binding" || kind == "unavailable bound config" {
				data, err := os.ReadFile(inst.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				var cfg map[string]any
				if err := json.Unmarshal(data, &cfg); err != nil {
					t.Fatal(err)
				}
				// Changing a model must not turn a shared runtime into an unbound one.
				cfg["model"] = "another-model"
				data, _ = json.Marshal(cfg)
				inst.ConfigPath = filepath.Join(dir, "copied-config.json")
				if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			proj, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "project only":
				proj.TargetBindings = nil
			case "binding only", "inactive binding":
				bound, _ := s.instanceStore.Get("fixture")
				bound.ProjectID = ""
				if err := s.instanceStore.Save(*bound); err != nil {
					t.Fatal(err)
				}
				if kind == "inactive binding" {
					proj.Status = project.PStatusPaused
				}
			case "stale config binding", "stale copied config binding":
				proj.TargetBindings[0].ConfigPath = filepath.Join(dir, "config.json")
				if err := s.instanceStore.Delete("fixture"); err != nil {
					t.Fatal(err)
				}
			case "unavailable bound config":
				if err := os.Remove(filepath.Join(dir, "config.json")); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			input := preview.Scope.Selection.Worker
			// A new task must not evade the runtime's project approval policy.
			input.TaskID, input.AttemptID = "alias-task", "alias-attempt"
			w := pickerWorkerCall(s, "/api/agents/alias/workers/read-only", input)
			if w.Code != http.StatusForbidden {
				t.Fatalf("unapproved runtime alias = %d %s", w.Code, w.Body)
			}
			assertPickerNoProcess(t, dir)
			approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
				t.Fatal("refused alias dispatch consumed approval or registered an attempt")
			}
		})
	}
}

func TestProbePickerReRegisteredRuntimeEscapesManagedBinding(t *testing.T) {
	for _, kind := range []string{"same config", "copied config", "inactive project", "empty instance config", "reused alias"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, _ := pickerWorkerFixtureState(t)
			preview := pickerWorkerRequest(t, s, sel)
			inst, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			if kind == "empty instance config" {
				broken := *inst
				broken.ProjectID, broken.ConfigPath = "", ""
				if err := s.instanceStore.Save(broken); err != nil {
					t.Fatal(err)
				}
			} else if err := s.instanceStore.Delete(inst.ID); err != nil {
				t.Fatal(err)
			}
			if kind == "reused alias" {
				data, err := os.ReadFile(inst.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				var cfg map[string]any
				if err := json.Unmarshal(data, &cfg); err != nil {
					t.Fatal(err)
				}
				home := filepath.Join(dir, "replacement-home")
				if err := os.Mkdir(home, 0o700); err != nil {
					t.Fatal(err)
				}
				cfg["codex_home"] = home
				data, _ = json.Marshal(cfg)
				replacement := *inst
				replacement.ID, replacement.ProjectID = "replacement", ""
				replacement.ConfigPath = filepath.Join(dir, "replacement-config.json")
				if err := os.WriteFile(replacement.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := s.instanceStore.Save(replacement); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "inactive project" {
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.Status = project.PStatusPaused
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "copied config" {
				data, err := os.ReadFile(inst.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				inst.ConfigPath = filepath.Join(dir, "copied-config.json")
				if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			inst.ID, inst.Name, inst.ProjectID = "alias", "alias", ""
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			input := preview.Scope.Selection.Worker
			input.TaskID, input.AttemptID = "alias-task", "alias-attempt"
			data, _ := json.Marshal(input)
			r := httptest.NewRequest(http.MethodPost, "/api/agents/alias/workers/read-only", strings.NewReader(string(data)))
			r.SetPathValue("name", "alias")
			w := httptest.NewRecorder()
			probes := 0
			s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
				probes++
				return nil, errors.New("unapproved preflight reached")
			})
			if w.Code != http.StatusForbidden || probes != 0 {
				t.Errorf("re-registered runtime reached preflight: HTTP %d, probes %d", w.Code, probes)
			}
			a, err := adapter.InspectCodexExec(inst.ConfigPath, inst.WorkspacePath)
			if err != nil {
				t.Fatal(err)
			}
			w = httptest.NewRecorder()
			s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
			if w.Code != http.StatusForbidden {
				t.Errorf("re-registered runtime passed final admission: HTTP %d", w.Code)
			}
			assertPickerNoProcess(t, dir)
			approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
				t.Fatal("refused dispatch consumed approval or registered an attempt")
			}
		})
	}
}

func TestProbePKI1RepointedBoundRecordEscapesManagedBinding(t *testing.T) {
	for _, kind := range []string{"same project", "detached project", "inactive project", "copied config", "explicit config", "explicit copied config"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixtureState(t)
			original, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(kind, "explicit") {
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.TargetBindings[0].ConfigPath = original.ConfigPath
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
			}
			preview := pickerWorkerRequest(t, s, sel)
			data, err := os.ReadFile(original.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(dir, "replacement-home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg["codex_home"] = home
			replacementData, _ := json.Marshal(cfg)
			replacement := *original
			replacement.ConfigPath = filepath.Join(dir, "replacement-config.json")
			if kind == "detached project" {
				replacement.ProjectID = ""
			}
			if err := os.WriteFile(replacement.ConfigPath, replacementData, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.instanceStore.Save(replacement); err != nil {
				t.Fatal(err)
			}
			if kind == "inactive project" {
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.Status = project.PStatusPaused
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
			}
			alias := *original
			alias.ID, alias.Name, alias.ProjectID = "alias", "alias", ""
			if strings.HasSuffix(kind, "copied config") {
				alias.ConfigPath = filepath.Join(dir, "copied-config.json")
				if err := os.WriteFile(alias.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.instanceStore.Save(alias); err != nil {
				t.Fatal(err)
			}
			input := preview.Scope.Selection.Worker
			input.TaskID, input.AttemptID = "alias-task", "alias-attempt"
			data, _ = json.Marshal(input)
			r := httptest.NewRequest(http.MethodPost, "/api/agents/alias/workers/read-only", strings.NewReader(string(data)))
			r.SetPathValue("name", "alias")
			w := httptest.NewRecorder()
			probes := 0
			s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
				probes++
				return nil, errors.New("unapproved preflight reached")
			})
			if w.Code != http.StatusForbidden || probes != 0 {
				t.Errorf("repointed binding reached preflight: HTTP %d, probes %d", w.Code, probes)
			}
			a, err := adapter.InspectCodexExec(alias.ConfigPath, alias.WorkspacePath)
			if err != nil {
				t.Fatal(err)
			}
			w = httptest.NewRecorder()
			s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
			if w.Code != http.StatusForbidden {
				t.Errorf("repointed binding passed reservation: HTTP %d", w.Code)
			}
			// The scoped sibling must also refuse a decision frozen before
			// repointing, even when ID, alias, project and model still match.
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(preview), credential); w.Code != http.StatusConflict {
				t.Errorf("repointed runtime retained frozen approval: HTTP %d", w.Code)
			}
			assertPickerNoProcess(t, dir)
			approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
				t.Fatal("refused dispatch consumed approval or registered an attempt")
			}
		})
	}
}

func TestProbePKI1ExplicitBindingConfigEditedInPlaceEscapes(t *testing.T) {
	for _, kind := range []string{"home", "workspace", "inactive", "restart"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixtureState(t)
			original, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			p, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			p.TargetBindings[0].ConfigPath = original.ConfigPath
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			preview := pickerWorkerRequest(t, s, sel)
			data, err := os.ReadFile(original.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			alias := *original
			alias.ID, alias.Name, alias.ProjectID = "alias", "alias", ""
			alias.ConfigPath = filepath.Join(dir, "copied-config.json")
			if err := os.WriteFile(alias.ConfigPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.instanceStore.Save(alias); err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			home := filepath.Join(dir, "replacement-home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if kind == "workspace" {
				cfg["cwd"] = home
				original.WorkspacePath = home
				if err := s.instanceStore.Save(*original); err != nil {
					t.Fatal(err)
				}
			} else {
				cfg["codex_home"] = home
			}
			data, _ = json.Marshal(cfg)
			if err := os.WriteFile(original.ConfigPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if kind == "inactive" {
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.Status = project.PStatusPaused
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "restart" {
				s.projectStore, err = project.NewStore()
				if err != nil {
					t.Fatal(err)
				}
			}
			input := preview.Scope.Selection.Worker
			input.TaskID, input.AttemptID = "alias-task", "alias-attempt"
			data, _ = json.Marshal(input)
			r := httptest.NewRequest(http.MethodPost, "/api/agents/alias/workers/read-only", strings.NewReader(string(data)))
			r.SetPathValue("name", "alias")
			w := httptest.NewRecorder()
			probes := 0
			s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
				probes++
				return nil, errors.New("unapproved preflight reached")
			})
			if w.Code != http.StatusForbidden || probes != 0 {
				t.Errorf("edited binding reached preflight: HTTP %d, probes %d, want 403/0", w.Code, probes)
			}
			a, err := adapter.InspectCodexExec(alias.ConfigPath, alias.WorkspacePath)
			if err != nil {
				t.Fatal(err)
			}
			w = httptest.NewRecorder()
			s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
			if w.Code != http.StatusForbidden {
				t.Errorf("edited binding passed reservation: HTTP %d", w.Code)
			}
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(preview), credential); w.Code != http.StatusConflict {
				t.Errorf("edited runtime retained frozen approval: HTTP %d", w.Code)
			}
			if w := pickerWorkerCall(s, "/api/picker/workers/request", sel); w.Code != http.StatusUnprocessableEntity {
				t.Errorf("edited binding offered a new scoped approval: HTTP %d", w.Code)
			}
			assertPickerNoProcess(t, dir)
			approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
				t.Fatal("refused dispatch consumed approval or registered an attempt")
			}
		})
	}
}

func TestPickerWorkerDirectAdmissionRechecksFrozenBindingAfterPreflight(t *testing.T) {
	s, dir, sel, _, _ := pickerWorkerFixtureState(t)
	p, err := s.projectStore.Get(sel.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	b := p.TargetBindings[0]
	p.TargetBindings = nil
	if err := s.projectStore.Save(*p); err != nil {
		t.Fatal(err)
	}
	original, err := s.instanceStore.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	original.ProjectID = ""
	if err := s.instanceStore.Save(*original); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(original.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	alias := *original
	alias.ID, alias.Name = "alias", "alias"
	alias.ConfigPath = filepath.Join(dir, "copied-config.json")
	if err := os.WriteFile(alias.ConfigPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.instanceStore.Save(alias); err != nil {
		t.Fatal(err)
	}
	input := sel.Worker
	input.Workspace = alias.WorkspacePath
	data, _ = json.Marshal(input)
	r := httptest.NewRequest(http.MethodPost, "/api/agents/alias/workers/read-only", strings.NewReader(string(data)))
	r.SetPathValue("name", "alias")
	w := httptest.NewRecorder()
	preflights := 0
	s.handleCodexWorkerUsing(w, r, func(_ context.Context, path, workspace string) (*adapter.CodexExec, error) {
		preflights++
		// Freeze a new binding while the original runtime is intact, then edit
		// only its file. Alias inspection and its allowlist remain unchanged.
		b.ConfigPath = original.ConfigPath
		fresh, err := s.projectStore.Get(sel.ProjectID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.projectStore.SetTargetBindings(sel.ProjectID, fresh.Revision, []project.TargetBinding{b}, []project.CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model}}); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(original.ConfigPath)
		if err != nil {
			t.Fatal(err)
		}
		var cfg map[string]any
		if err := json.Unmarshal(data, &cfg); err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(dir, "replacement-home")
		if err := os.Mkdir(home, 0o700); err != nil {
			t.Fatal(err)
		}
		cfg["codex_home"] = home
		data, _ = json.Marshal(cfg)
		if err := os.WriteFile(original.ConfigPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return adapter.InspectCodexExec(path, workspace)
	})
	if w.Code != http.StatusForbidden || preflights != 1 || len(s.codexWorkers) != 0 {
		t.Fatalf("edited binding passed final admission: HTTP %d, preflights %d, jobs %d", w.Code, preflights, len(s.codexWorkers))
	}
	var reservations int
	if err := s.codexWorkerStore.db.QueryRow("SELECT COUNT(*) FROM codex_workers").Scan(&reservations); err != nil {
		t.Fatal(err)
	}
	if reservations != 0 {
		t.Fatal("rejected admission retained a durable reservation")
	}
	assertPickerNoProcess(t, dir)
}

func TestPickerWorkerDirectAdmissionRefusesBindingLostDuringPreflight(t *testing.T) {
	for _, kind := range []string{"deleted record", "repointed record"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, _ := pickerWorkerFixtureState(t)
			// The independent config path permits an unrelated direct runtime. Losing
			// that path during probes must revoke admission even if the bound ID exists.
			p, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			p.TargetBindings[0].ConfigPath = filepath.Join(dir, "config.json")
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			preview := pickerWorkerRequest(t, s, sel)
			inst, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(inst.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			// An unrelated unbound runtime is eligible while the binding retains
			// its independently persisted config.
			home := filepath.Join(dir, "distinct-home")
			if err := os.Mkdir(home, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg["codex_home"] = home
			data, _ = json.Marshal(cfg)
			inst.ID, inst.Name, inst.ProjectID = "distinct", "distinct", ""
			inst.ConfigPath = filepath.Join(dir, "distinct-config.json")
			if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			input := preview.Scope.Selection.Worker
			input.TaskID, input.AttemptID = "distinct-task", "distinct-attempt"
			data, _ = json.Marshal(input)
			r := httptest.NewRequest(http.MethodPost, "/api/agents/distinct/workers/read-only", strings.NewReader(string(data)))
			r.SetPathValue("name", "distinct")
			w := httptest.NewRecorder()
			preflights := 0
			s.handleCodexWorkerUsing(w, r, func(_ context.Context, configPath, workspace string) (*adapter.CodexExec, error) {
				preflights++
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.TargetBindings[0].ConfigPath = ""
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
				if kind == "deleted record" {
					if err := s.instanceStore.Delete("fixture"); err != nil {
						t.Fatal(err)
					}
				} else {
					bound, err := s.instanceStore.Get("fixture")
					if err != nil {
						t.Fatal(err)
					}
					bound.ConfigPath = configPath
					if err := s.instanceStore.Save(*bound); err != nil {
						t.Fatal(err)
					}
				}
				return adapter.InspectCodexExec(configPath, workspace)
			})
			if w.Code != http.StatusForbidden || preflights != 1 || len(s.codexWorkers) != 0 {
				t.Fatalf("unresolved binding passed post-preflight admission: HTTP %d, preflights %d, jobs %d", w.Code, preflights, len(s.codexWorkers))
			}
			var reservations int
			if err := s.codexWorkerStore.db.QueryRow("SELECT COUNT(*) FROM codex_workers").Scan(&reservations); err != nil {
				t.Fatal(err)
			}
			if reservations != 0 {
				t.Fatal("rejected admission retained a durable reservation")
			}
			assertPickerNoProcess(t, dir)
			approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if err != nil || approval.State != approvals.Requested {
				t.Fatal("rejected admission changed scoped approval")
			}
		})
	}
}

func TestProbePickerRespelledRuntimeBypassesScopedApproval(t *testing.T) {
	for _, spelling := range []string{"case", "firmlink"} {
		for _, field := range []string{"codex_home", "cwd", "both"} {
			t.Run(spelling+"/"+field, func(t *testing.T) {
				s, dir, sel, _, _ := pickerWorkerFixtureState(t)
				// Persist the binding's config so these cases exercise physical
				// runtime alias detection rather than pathless-binding refusal.
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.TargetBindings[0].ConfigPath = filepath.Join(dir, "config.json")
				if err := s.projectStore.Save(*p); err != nil {
					t.Fatal(err)
				}
				preview := pickerWorkerRequest(t, s, sel)
				inst, err := s.instanceStore.Get("fixture")
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(inst.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				var cfg map[string]any
				if err := json.Unmarshal(data, &cfg); err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"codex_home", "cwd"} {
					if field != "both" && field != key {
						continue
					}
					original, err := filepath.EvalSymlinks(cfg[key].(string))
					if err != nil {
						t.Fatal(err)
					}
					alias := filepath.Join(filepath.Dir(original), strings.ToUpper(filepath.Base(original)))
					if spelling == "firmlink" {
						alias = "/System/Volumes/Data" + original
					}
					left, err := os.Stat(original)
					if err != nil {
						t.Fatal(err)
					}
					right, err := os.Stat(alias)
					if os.IsNotExist(err) {
						t.Skip("filesystem does not support this directory spelling")
					}
					if err != nil || !os.SameFile(left, right) {
						t.Fatalf("alias is not the same directory: %v", err)
					}
					resolved, err := filepath.EvalSymlinks(alias)
					if err != nil {
						t.Fatal(err)
					}
					if resolved == original {
						t.Skip("EvalSymlinks already collapses this directory spelling")
					}
					cfg[key] = alias
				}
				inst.ID, inst.Name, inst.ProjectID = "alias", "alias", ""
				inst.WorkspacePath = cfg["cwd"].(string)
				inst.ConfigPath = filepath.Join(dir, "respelled-config.json")
				data, _ = json.Marshal(cfg)
				if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := s.instanceStore.Save(*inst); err != nil {
					t.Fatal(err)
				}
				input := preview.Scope.Selection.Worker
				input.TaskID, input.AttemptID, input.Workspace = "alias-task", "alias-attempt", inst.WorkspacePath
				data, _ = json.Marshal(input)
				r := httptest.NewRequest(http.MethodPost, "/api/agents/alias/workers/read-only", strings.NewReader(string(data)))
				r.SetPathValue("name", "alias")
				w := httptest.NewRecorder()
				probes := 0
				s.handleCodexWorkerUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
					probes++
					return nil, errors.New("unapproved preflight reached")
				})
				if w.Code != http.StatusForbidden || probes != 0 {
					t.Errorf("respelled runtime reached preflight: HTTP %d, probes %d", w.Code, probes)
				}
				// Final admission uses a frozen adapter and must enforce the same identity.
				a, err := adapter.InspectCodexExec(inst.ConfigPath, inst.WorkspacePath)
				if err != nil {
					t.Fatal(err)
				}
				w = httptest.NewRecorder()
				s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
				if w.Code != http.StatusForbidden {
					t.Errorf("respelled runtime passed final admission: HTTP %d", w.Code)
				}
				assertPickerNoProcess(t, dir)
				approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
				if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
					t.Fatal("refused alias dispatch consumed approval or registered an attempt")
				}
			})
		}
	}
}

func TestPickerWorkerDirectAliasAdmissionRechecksRuntimeAfterPreflight(t *testing.T) {
	for _, kind := range []string{"binding added", "alias retargeted", "alias removed"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, workspace := workerServerFixture(t)
			a, err := adapter.NewCodexExec(context.Background(), filepath.Join(dir, "config.json"), workspace)
			if err != nil {
				t.Fatal(err)
			}
			inst, _ := s.instanceStore.Get("fixture")
			alias := *inst
			alias.ID, alias.Name = "alias", "alias"
			if err := s.instanceStore.Save(alias); err != nil {
				t.Fatal(err)
			}
			// A project assignment lands while the direct request is in preflight.
			inst.ProjectID = "new-project"
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			if kind == "alias retargeted" {
				data, _ := os.ReadFile(alias.ConfigPath)
				var cfg map[string]any
				_ = json.Unmarshal(data, &cfg)
				home := filepath.Join(dir, "different-home")
				if err := os.Mkdir(home, 0o700); err != nil {
					t.Fatal(err)
				}
				cfg["codex_home"] = home
				data, _ = json.Marshal(cfg)
				alias.ConfigPath = filepath.Join(dir, "retargeted-config.json")
				if err := os.WriteFile(alias.ConfigPath, data, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := s.instanceStore.Save(alias); err != nil {
					t.Fatal(err)
				}
			} else if kind == "alias removed" {
				if err := s.instanceStore.Delete(alias.ID); err != nil {
					t.Fatal(err)
				}
			}
			input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt", Workspace: a.Preflight().Workspace, Prompt: "Read fixture"}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.SetPathValue("name", alias.Name)
			w := httptest.NewRecorder()
			s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
			if w.Code != http.StatusForbidden || len(s.codexWorkers) != 0 {
				t.Fatalf("runtime changed after preflight admitted a job: %d", w.Code)
			}
			if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
				t.Fatal("runtime changed after preflight launched work")
			}
		})
	}
}

func TestPickerWorkerDirectDistinctRuntimeRemainsAvailable(t *testing.T) {
	for _, kind := range []string{"different home", "different workspace", "legacy explicit"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, _ := pickerWorkerFixtureState(t)
			inst, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			// Direct dispatch needs a config persisted in the binding itself;
			// the mutable instance record cannot establish separation.
			p, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			p.TargetBindings[0].ConfigPath = inst.ConfigPath
			if err := s.projectStore.Save(*p); err != nil {
				t.Fatal(err)
			}
			if kind == "legacy explicit" {
				// Simulate a persisted pre-fingerprint binding, without using a
				// write API that strips caller authority and preserves identity.
				p, err := s.projectStore.Get(sel.ProjectID)
				if err != nil {
					t.Fatal(err)
				}
				p.TargetBindings[0].CodexRuntimeIdentity = ""
				data, _ := json.Marshal(p)
				if err := os.WriteFile(filepath.Join(dir, ".eyrie", "projects", p.ID+".json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(inst.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			var cfg map[string]any
			if err := json.Unmarshal(data, &cfg); err != nil {
				t.Fatal(err)
			}
			other := filepath.Join(dir, "other")
			if err := os.Mkdir(other, 0o700); err != nil {
				t.Fatal(err)
			}
			if kind == "different home" || kind == "legacy explicit" {
				cfg["codex_home"] = other
			} else {
				cfg["cwd"], inst.WorkspacePath = other, other
			}
			data, _ = json.Marshal(cfg)
			inst.ID, inst.Name, inst.ProjectID = "distinct", "distinct", ""
			inst.ConfigPath = filepath.Join(dir, "distinct-config.json")
			if err := os.WriteFile(inst.ConfigPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt", Workspace: inst.WorkspacePath, Prompt: "Read fixture"}
			s.codexWorkerMu.Lock()
			err = s.checkDirectCodexWorker(inst.Name, input, nil)
			s.codexWorkerMu.Unlock()
			if kind == "legacy explicit" {
				if err == nil {
					t.Fatal("legacy mutable config established runtime separation")
				}
				assertPickerNoProcess(t, dir)
				return
			}
			if err != nil {
				t.Fatalf("distinct unbound runtime inspection = %v", err)
			}
			requireWorkerContainment(t)
			w := pickerWorkerCall(s, "/api/agents/distinct/workers/read-only", input)
			if w.Code != http.StatusAccepted {
				t.Fatalf("distinct unbound runtime = %d %s", w.Code, w.Body)
			}
			waitWorkerJob(t, s, input.AttemptID)
		})
	}
}

func TestPickerWorkerDirectAdmissionRechecksBindingAfterPreflight(t *testing.T) {
	s, dir, workspace := workerServerFixture(t)
	a, err := adapter.NewCodexExec(context.Background(), filepath.Join(dir, "config.json"), workspace)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := s.instanceStore.Get("fixture")
	if err != nil {
		t.Fatal(err)
	}
	inst.ProjectID = "new-project"
	if err := s.instanceStore.Save(*inst); err != nil {
		t.Fatal(err)
	}
	input := codexWorkerRequest{RequestID: "request", TaskID: "task", AttemptID: "attempt", Workspace: a.Preflight().Workspace, Prompt: "Read fixture"}
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.SetPathValue("name", "fixture")
	w := httptest.NewRecorder()
	s.admitCodexWorker(w, r, input, a, harness.Request{}, nil)
	if w.Code != http.StatusForbidden || len(s.codexWorkers) != 0 {
		t.Fatalf("binding added after preflight admitted a job: %d", w.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("binding added after preflight launched work")
	}
}

func TestProbePickerApprovedTaskRetriedWithoutApproval(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusAccepted {
		t.Fatalf("approved attempt = %d %s", w.Code, w.Body)
	}
	waitWorkerJob(t, s, sel.Worker.AttemptID)
	before, _ := os.ReadFile(filepath.Join(dir, "invocations"))
	input := p.Scope.Selection.Worker
	input.RetryOf, input.AttemptID, input.Prompt = input.AttemptID, "retry", "Different, unapproved prompt"
	data, _ := json.Marshal(input)
	w := httptest.NewRecorder()
	s.server.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost,
		"/api/agents/fixture/workers/read-only", strings.NewReader(string(data))))
	if w.Code != http.StatusForbidden {
		t.Fatalf("unapproved retry = %d %s", w.Code, w.Body)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "invocations"))
	if string(before) != string(after) {
		t.Fatal("unapproved retry invoked the CLI")
	}
}

func TestPickerWorkerDirectRouteCannotDowngradeBindingOrApproval(t *testing.T) {
	for _, kind := range []string{"instance project only", "binding ID only", "binding alias only", "inactive project", "forged headers and session", "removed binding", "removed binding after restart"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixture(t)
			p := pickerWorkerRequest(t, s, sel)
			input := p.Scope.Selection.Worker
			var before []byte
			if strings.HasPrefix(kind, "removed binding") {
				if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusAccepted {
					t.Fatalf("approved attempt = %d %s", w.Code, w.Body)
				}
				waitWorkerJob(t, s, input.AttemptID)
				before, _ = os.ReadFile(filepath.Join(dir, "invocations"))
				input.RetryOf, input.AttemptID, input.Prompt = input.AttemptID, "retry", "Unapproved retry prompt"
			}
			inst, err := s.instanceStore.Get("fixture")
			if err != nil {
				t.Fatal(err)
			}
			proj, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "instance project only":
				proj.TargetBindings = nil
			case "binding ID only":
				inst.ProjectID = ""
				proj.TargetBindings[0].RuntimeAlias = "stale-alias"
			case "binding alias only":
				inst.ProjectID = ""
				proj.TargetBindings[0].RuntimeInstanceID = "stale-id"
			case "inactive project":
				inst.ProjectID = ""
				proj.Status = project.PStatusPaused
			case "removed binding", "removed binding after restart":
				inst.ProjectID, proj.TargetBindings = "", nil
			}
			if err := s.instanceStore.Save(*inst); err != nil {
				t.Fatal(err)
			}
			if err := s.projectStore.Save(*proj); err != nil {
				t.Fatal(err)
			}
			if kind == "removed binding after restart" {
				s = reopenWorkerFixture(t, s, dir)
			}
			data, _ := json.Marshal(input)
			r := httptest.NewRequest(http.MethodPost, "/api/agents/fixture/workers/read-only", strings.NewReader(string(data)))
			if kind == "forged headers and session" {
				r.Header.Set("Origin", "http://127.0.0.1:7200")
				r.Header.Set("Sec-Fetch-Site", "same-origin")
				r.Header.Set(pickerDecisionHeader, credential)
			}
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("direct dispatch = %d %s", w.Code, w.Body)
			}
			if before == nil {
				assertPickerNoProcess(t, dir)
			} else if after, _ := os.ReadFile(filepath.Join(dir, "invocations")); string(before) != string(after) {
				t.Fatal("refused direct retry invoked the CLI")
			}
		})
	}
}

func TestPickerWorkerApprovalLaunchesSelectedRuntimeOnce(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "output"), []byte("{\"type\":\"thread.started\",\"thread_id\":\"fixture-session\"}\n{\"type\":\"turn.completed\",\"model\":\"fixture-model\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := pickerWorkerRequest(t, s, sel)
	assertPickerNoProcess(t, dir)
	approval, _ := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if approval.State != approvals.Requested {
		t.Fatal("click granted approval")
	}
	body := pickerWorkerDecision(p)
	w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential)
	if w.Code != http.StatusAccepted {
		t.Fatalf("approval = %d %s", w.Code, w.Body)
	}
	job := waitWorkerJob(t, s, sel.Worker.AttemptID)
	record := job.recorder.snapshot()
	if record.OfferingID != sel.OfferingID || record.ApprovalID != p.ApprovalID {
		t.Fatalf("admission lost approval identity: %+v", record)
	}
	receipts := job.recorder.Receipts()
	if len(receipts) != 3 || receipts[2].OfferingID != sel.OfferingID || receipts[2].Harness != sel.Harness ||
		receipts[2].Model != sel.Model || receipts[2].ActualModel != sel.Model || receipts[2].ApprovalID != p.ApprovalID || !job.exitConfirmed {
		t.Fatalf("receipt lost selection = %+v", receipts)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	if !strings.Contains(string(args), "--model\nfixture-model\n") || !strings.Contains(string(args), "--sandbox\nread-only\n") {
		t.Fatalf("wrong CLI selection: %s", args)
	}
	prompt, _ := os.ReadFile(filepath.Join(dir, "prompt"))
	cwd, _ := os.ReadFile(filepath.Join(dir, "cwd"))
	if string(prompt) != sel.Worker.Prompt || strings.TrimSpace(string(cwd)) != p.Scope.Preflight.Workspace {
		t.Fatal("runtime prompt/workspace differ")
	}
	approval, _ = s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if approval.State != approvals.Consumed {
		t.Fatal("approval not consumed")
	}
	beforeReplay, _ := os.ReadFile(filepath.Join(dir, "invocations"))
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); w.Code != http.StatusConflict {
		t.Fatal("approval replay accepted")
	}
	afterReplay, _ := os.ReadFile(filepath.Join(dir, "invocations"))
	if string(beforeReplay) != string(afterReplay) {
		t.Fatal("replayed approval invoked the CLI")
	}
	attempts, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(attempts) != "attempt\n" {
		t.Fatalf("attempt count = %q", attempts)
	}
}

func TestPickerWorkerRefusesDeniedExpiredChangedOrUntyped(t *testing.T) {
	for _, kind := range []string{"deny", "expiry", "typed", "hash", "model", "harness", "project", "task", "prompt", "offering", "limits", "attempt", "workspace", "config", "project revision", "catalog"} {
		t.Run(kind, func(t *testing.T) {
			s, dir, sel, now, credential := pickerWorkerFixtureState(t)
			p := pickerWorkerRequest(t, s, sel)
			changed := p.Scope.Selection
			body := pickerWorkerDecision(p)
			switch kind {
			case "deny":
				body["decision"] = "deny"
				if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); w.Code != 200 {
					t.Fatalf("deny = %d", w.Code)
				}
				body["decision"] = "approve"
			case "expiry":
				*now = now.Add(pickerWorkerApprovalTTL)
			case "typed":
				body["typed"] = "approve"
			case "hash":
				body["payload_hash"] = strings.Repeat("0", 64)
			case "model":
				changed.Model = "other"
			case "harness":
				changed.Harness = "codex"
			case "project":
				changed.ProjectID = "missing"
			case "task":
				changed.Worker.TaskID = "other"
			case "prompt":
				changed.Worker.Prompt = "Changed prompt"
			case "offering":
				changed.OfferingID = "missing"
			case "limits":
				changed.TimeoutSeconds = 121
			case "attempt":
				changed.Worker.AttemptID = "other"
			case "workspace":
				changed.Worker.Workspace = dir
			case "config":
				path := filepath.Join(dir, "config.json")
				data, _ := os.ReadFile(path)
				if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
					t.Fatal(err)
				}
			case "project revision":
				proj, _ := s.projectStore.Get(sel.ProjectID)
				proj.Description = "Changed project"
				if err := s.projectStore.Save(*proj); err != nil {
					t.Fatal(err)
				}
			case "catalog":
				path := filepath.Join(dir, "catalog.stub.json")
				data, _ := os.ReadFile(path)
				if err := os.WriteFile(path, []byte(strings.Replace(string(data), "Fixture model", "Changed model", 1)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			body["selection"] = changed
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential); w.Code == http.StatusAccepted {
				t.Fatal("invalid approval dispatched")
			}
			assertPickerNoProcess(t, dir)
		})
	}
}

func TestPickerWorkerConcurrentApprovalAndRetryGuards(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	var wg sync.WaitGroup
	statuses := make(chan int, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses <- pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential).Code
		}()
	}
	wg.Wait()
	close(statuses)
	accepted := 0
	for code := range statuses {
		if code == http.StatusAccepted {
			accepted++
		} else if code != http.StatusConflict {
			t.Fatalf("unexpected decision = %d", code)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted %d concurrent decisions", accepted)
	}
	waitWorkerJob(t, s, sel.Worker.AttemptID)
	sel.Worker.AttemptID = "next"
	p = pickerWorkerRequest(t, s, sel)
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusConflict {
		t.Fatal("task silently retried")
	}
	sel.Worker.RetryOf = "attempt"
	p = pickerWorkerRequest(t, s, sel)
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusAccepted {
		t.Fatalf("approved explicit retry = %d %s", w.Code, w.Body)
	}
	waitWorkerJob(t, s, "next")
	attempts, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(attempts) != "attempt\nattempt\n" {
		t.Fatalf("retry count = %q", attempts)
	}
}

func TestPickerWorkerDecisionRequiresLocalUI(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	for _, kind := range []string{"no headers", "cross-site", "foreign host"} {
		data, _ := json.Marshal(pickerWorkerDecision(p))
		r := httptest.NewRequest("POST", "http://localhost/api/picker/workers/decide", strings.NewReader(string(data)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(pickerDecisionHeader, credential)
		if kind != "no headers" {
			r.Header.Set("Origin", "http://localhost")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
		}
		if kind == "cross-site" {
			r.Header.Set("Origin", "http://other.invalid")
		}
		if kind == "foreign host" {
			r.Host = "other.invalid"
			r.Header.Set("Origin", "http://other.invalid")
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s = %d", kind, w.Code)
		}
	}
	assertPickerNoProcess(t, dir)
}

// Reproduce the independent probe: a local script requests its own approval,
// reconstructs the typed phrase, then forges browser headers to self-approve.
func TestPickerWorkerProbeForgedHeadersSelfApproveAndLaunch(t *testing.T) {
	s, dir, sel := productionPickerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	assertPickerNoProcess(t, dir)
	for _, decision := range []string{"approve", "deny"} {
		body := pickerWorkerDecision(p)
		body["decision"] = decision
		// pickerWorkerCall supplies Origin and Sec-Fetch-Site, but no credential.
		w := pickerWorkerCall(s, "/api/picker/workers/decide", body)
		if w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("forged-header %s = %d", decision, w.Code)
		}
		approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
		if err != nil || approval.State != approvals.Requested || approval.DecidedBy != "" || approval.DecidedVia != "" {
			t.Fatal("forged-header decision changed approval")
		}
		assertPickerNoProcess(t, dir)
		if len(s.codexWorkers) != 0 {
			t.Fatal("forged-header decision admitted a worker")
		}
	}
}

func TestPickerWorkerDecisionRequiresProvisionedSession(t *testing.T) {
	for _, decision := range []string{"approve", "deny"} {
		for _, scenario := range []string{"missing", "wrong_session", "expired", "unprovisioned", "zero_session", "malformed", "short", "previous_session"} {
			t.Run(decision+"/"+scenario, func(t *testing.T) {
				s, dir, sel, _, credential := pickerWorkerFixture(t)
				p := pickerWorkerRequest(t, s, sel)
				if w := pickerWorkerCall(s, "/api/picker/workers/request", sel); strings.Contains(w.Body.String(), credential) {
					t.Fatal("request exposed session credential")
				}
				switch scenario {
				case "missing":
					credential = ""
				case "wrong_session":
					_, other, err := newPickerDecisionSession()
					if err != nil {
						t.Fatal("fixture decision session unavailable")
					}
					credential = other
				case "expired":
					s.pickerDecisionSession.expiresAt = time.Now()
				case "unprovisioned":
					s.pickerDecisionSession = nil
				case "zero_session":
					s.pickerDecisionSession = &pickerDecisionSession{expiresAt: time.Now().Add(time.Hour)}
				case "malformed":
					credential = "!invalid"
				case "short":
					credential = "AA"
				case "previous_session":
					session, _, err := newPickerDecisionSession()
					if err != nil {
						t.Fatal("fixture decision session unavailable")
					}
					s.pickerDecisionSession = session
				}
				body := pickerWorkerDecision(p)
				body["decision"] = decision
				w := pickerWorkerCall(s, "/api/picker/workers/decide", body, credential)
				if w.Code != http.StatusForbidden || w.Header().Get("Set-Cookie") != "" {
					t.Fatalf("unauthenticated decision = %d", w.Code)
				}
				approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
				if err != nil || approval.State != approvals.Requested || approval.DecidedBy != "" || approval.DecidedVia != "" {
					t.Fatal("unauthenticated decision changed approval")
				}
				assertPickerNoProcess(t, dir)
				if len(s.codexWorkers) != 0 {
					t.Fatal("unauthenticated decision admitted a worker")
				}
			})
		}
	}
}

type pickerDecisionPausedBody struct {
	io.Reader
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *pickerDecisionPausedBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered); <-b.release })
	return b.Reader.Read(p)
}

func TestPickerWorkerSessionReplacedAfterAuthenticationCannotAdmit(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	replacement, _, err := newPickerDecisionSession()
	if err != nil {
		t.Fatal("replacement decision session unavailable")
	}
	data, _ := json.Marshal(pickerWorkerDecision(p))
	body := &pickerDecisionPausedBody{Reader: strings.NewReader(string(data)), entered: make(chan struct{}), release: make(chan struct{})}
	r := httptest.NewRequest("POST", "http://127.0.0.1:7200/api/picker/workers/decide", body)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", requestOrigin(r))
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set(pickerDecisionHeader, credential)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.server.Handler.ServeHTTP(w, r) }()
	// Pause after the initial credential check, then replace the session.
	// Admission must recheck authority without consuming the approval.
	select {
	case <-body.entered:
	case <-time.After(3 * time.Second):
		close(body.release)
		t.Fatal("decision did not reach authenticated body decode")
	}
	s.pickerDecisionSession.mu.Lock()
	s.pickerDecisionSession.digest = replacement.digest
	s.pickerDecisionSession.expiresAt = replacement.expiresAt
	s.pickerDecisionSession.mu.Unlock()
	close(body.release)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("decision did not finish")
	}
	if w.Code != http.StatusConflict {
		t.Fatalf("replaced session admitted decision: %d", w.Code)
	}
	approval, err := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if err != nil || approval.State != approvals.Requested {
		t.Fatal("replaced session consumed approval")
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("replaced session launched an attempt")
	}
	s.codexWorkerMu.Lock()
	defer s.codexWorkerMu.Unlock()
	if len(s.codexWorkers) != 0 {
		t.Fatal("replaced session occupied a worker slot")
	}
}

func TestPickerWorkerTargetsAndUnresolvedScopeFailClosed(t *testing.T) {
	s, dir, sel, _, _ := pickerWorkerFixture(t)
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/api/picker/workers/targets?offering="+sel.OfferingID, nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), sel.AgentID) || !strings.Contains(w.Body.String(), sel.ProjectID) {
		t.Fatalf("bound targets = %d %s", w.Code, w.Body)
	}
	for _, kind := range []string{"unknown project", "unknown agent", "wrong model", "wrong harness", "timeout", "empty prompt"} {
		changed := sel
		switch kind {
		case "unknown project":
			changed.ProjectID = "unknown"
		case "unknown agent":
			changed.AgentID = "unknown"
		case "wrong model":
			changed.Model = "other-model"
		case "wrong harness":
			changed.Harness = "other-harness"
		case "timeout":
			changed.TimeoutSeconds = 0
		case "empty prompt":
			changed.Worker.Prompt = ""
		}
		if w := pickerWorkerCall(s, "/api/picker/workers/request", changed); w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s = %d %s", kind, w.Code, w.Body)
		}
	}
	assertPickerNoProcess(t, dir)
}

func TestPickerWorkerPersistenceFailureDoesNotLaunch(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	p := pickerWorkerRequest(t, s, sel)
	if err := s.codexWorkerStore.db.Close(); err != nil {
		t.Fatal(err)
	}
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("failed admission = %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(filepath.Join(dir, "attempts")); !os.IsNotExist(err) {
		t.Fatal("worker launched without durable admission")
	}
	approval, _ := s.pickerApprovals.Get(context.Background(), p.ApprovalID)
	if approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
		t.Fatal("rejected reservation consumed approval or registered a worker")
	}
}

func TestPickerWorkerActualModelMismatchFailsWithoutFallback(t *testing.T) {
	s, dir, sel, _, credential := pickerWorkerFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "output"), []byte("{\"type\":\"turn.completed\",\"model\":\"other-model\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := pickerWorkerRequest(t, s, sel)
	if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(p), credential); w.Code != http.StatusAccepted {
		t.Fatalf("approve = %d %s", w.Code, w.Body)
	}
	job := waitWorkerJob(t, s, sel.Worker.AttemptID)
	receipts := job.recorder.Receipts()
	last := receipts[len(receipts)-1]
	if last.State != "failed" || last.Model != sel.Model || last.ActualModel != "other-model" {
		t.Fatalf("mismatched actual model = %+v", last)
	}
	attempts, _ := os.ReadFile(filepath.Join(dir, "attempts"))
	if string(attempts) != "attempt\n" {
		t.Fatal("mismatch launched a fallback attempt")
	}
}

func TestPickerWorkerForeignMachineBindingRefusesRequestAndApproval(t *testing.T) {
	for _, requested := range []bool{false, true} {
		t.Run(fmt.Sprintf("already_requested=%t", requested), func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixture(t)
			var preview pickerWorkerPreview
			if requested {
				preview = pickerWorkerRequest(t, s, sel)
			}
			p, err := s.projectStore.Get(sel.ProjectID)
			if err != nil {
				t.Fatal(err)
			}
			b := p.TargetBindings[0]
			b.MachineID += "-foreign"
			if _, err := s.projectStore.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, []project.CatalogOffering{{ID: b.OfferingID, Runtime: "codex", Model: b.ModelMapping.Model}}); err != nil {
				t.Fatal(err)
			}
			// The instance, model, alias and config still match. Only the machine differs.
			w := httptest.NewRecorder()
			s.mux.ServeHTTP(w, httptest.NewRequest("GET", "http://localhost/api/picker/workers/targets?offering="+sel.OfferingID, nil))
			if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != "[]" {
				t.Fatalf("foreign target listed: %d %s", w.Code, w.Body)
			}
			if w := pickerWorkerCall(s, "/api/picker/workers/request", sel); w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("foreign request = %d %s", w.Code, w.Body)
			}
			if requested {
				if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(preview), credential); w.Code != http.StatusConflict {
					t.Fatalf("foreign approval = %d %s", w.Code, w.Body)
				}
				approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
				if err != nil || approval.State != approvals.Requested {
					t.Fatalf("foreign approval consumed: %+v %v", approval, err)
				}
			}
			assertPickerNoProcess(t, dir)
		})
	}
}

// The injected probe blocks deterministically to check that the authenticated
// picker path owns its reservation and preserves rejected dispatch approvals.
func TestPickerWorkerPreflightCancellationPreservesApproval(t *testing.T) {
	for _, route := range []string{"attempt cancel", "shutdown"} {
		t.Run(route, func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixture(t)
			preview := pickerWorkerRequest(t, s, sel)
			started, release := make(chan struct{}), make(chan struct{})
			response := make(chan *httptest.ResponseRecorder, 1)
			var probeCtx context.Context
			body, _ := json.Marshal(pickerWorkerDecision(preview))
			r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7200/api/picker/workers/decide", strings.NewReader(string(body)))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", "http://127.0.0.1:7200")
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			r.Header.Set(pickerDecisionHeader, credential)
			go func() {
				w := httptest.NewRecorder()
				s.handlePickerWorkerDecisionUsing(w, r, func(ctx context.Context, config, workspace string) (*adapter.CodexExec, error) {
					probeCtx = ctx
					close(started)
					<-release
					return adapter.InspectCodexExec(config, workspace)
				})
				response <- w
			}()
			<-started
			t.Cleanup(func() {
				close(release)
				w := <-response
				if w.Code != http.StatusServiceUnavailable {
					t.Errorf("cancelled preflight = %d %s", w.Code, w.Body)
				}
				approval, err := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
				if err != nil || approval.State != approvals.Requested || len(s.codexWorkers) != 0 {
					t.Error("cancelled preflight consumed approval or retained a confirmed reservation")
				}
				assertPickerNoProcess(t, dir)
			})
			if route == "attempt cancel" {
				w := httptest.NewRecorder()
				s.mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/codex-workers/"+sel.Worker.AttemptID+"/cancel", nil))
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"finalized":false`) {
					t.Fatalf("cancel reservation = %d %s", w.Code, w.Body)
				}
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
				defer cancel()
				if err := s.stopCodexWorkers(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown during pending cleanup = %v", err)
				}
			}
			if probeCtx.Err() != context.Canceled {
				t.Fatal("stop did not reach picker preflight")
			}
			s.codexWorkerMu.Lock()
			job := s.codexWorkers[sel.Worker.AttemptID]
			s.codexWorkerMu.Unlock()
			if job == nil || job.recorder.snapshot().ApprovalID != preview.ApprovalID || job.recorder.snapshot().OfferingID != sel.OfferingID {
				t.Fatal("preflight reservation lost selected identity")
			}
			select {
			case <-job.done:
				t.Fatal("cancellation released the slot before probe exit")
			default:
			}
			if w := pickerWorkerCall(s, "/api/picker/workers/decide", pickerWorkerDecision(preview), credential); w.Code != http.StatusConflict && w.Code != http.StatusServiceUnavailable {
				t.Fatalf("competing decision bypassed reservation = %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestPickerWorkerRejectedPreflightPreservesApprovalAndContainment(t *testing.T) {
	for _, escaped := range []bool{false, true} {
		t.Run(fmt.Sprintf("escaped=%t", escaped), func(t *testing.T) {
			s, dir, sel, _, credential := pickerWorkerFixtureState(t)
			preview := pickerWorkerRequest(t, s, sel)
			body, _ := json.Marshal(pickerWorkerDecision(preview))
			calls := 0
			send := func() *httptest.ResponseRecorder {
				r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7200/api/picker/workers/decide", strings.NewReader(string(body)))
				r.Header.Set("Origin", "http://127.0.0.1:7200")
				r.Header.Set("Sec-Fetch-Site", "same-origin")
				r.Header.Set(pickerDecisionHeader, credential)
				w := httptest.NewRecorder()
				s.handlePickerWorkerDecisionUsing(w, r, func(context.Context, string, string) (*adapter.CodexExec, error) {
					calls++
					err := harness.ErrUnsupported
					if escaped {
						err = errors.Join(err, adapter.ErrCodexWorkerEscapeSuspected)
					}
					return nil, err
				})
				return w
			}
			if w := send(); w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("rejected preflight = %d %s", w.Code, w.Body)
			}
			approval, _ := s.pickerApprovals.Get(context.Background(), preview.ApprovalID)
			if approval.State != approvals.Requested {
				t.Fatal("rejected preflight consumed approval")
			}
			if escaped {
				job := s.codexWorkers[sel.Worker.AttemptID]
				if job == nil || job.exitConfirmed || job.containment != "escape suspected" {
					t.Fatal("unconfirmed preflight released its slot")
				}
				receipts := job.recorder.Receipts()
				if len(receipts) != 1 || receipts[0].ApprovalID != preview.ApprovalID || receipts[0].OfferingID != sel.OfferingID || receipts[0].Model != sel.Model {
					t.Fatalf("quarantine receipt lost frozen selection = %+v", receipts)
				}
				if w := send(); w.Code != http.StatusConflict || calls != 1 {
					t.Fatal("unconfirmed preflight allowed more probes")
				}
				restored := reopenWorkerFixture(t, s, dir)
				job = restored.codexWorkers[sel.Worker.AttemptID]
				if job == nil || job.exitConfirmed || job.recorder.snapshot().ApprovalID != preview.ApprovalID {
					t.Fatal("restart discarded quarantine or approval identity")
				}
			} else {
				if w := send(); w.Code != http.StatusUnprocessableEntity || calls != 2 || len(s.codexWorkers) != 0 {
					t.Fatal("confirmed preflight rejection consumed the attempt or slot")
				}
			}
			assertPickerNoProcess(t, dir)
		})
	}
}
