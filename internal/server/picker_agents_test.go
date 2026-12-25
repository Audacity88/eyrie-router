package server

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Audacity88/eyrie-router/internal/instance"
	"github.com/Audacity88/eyrie-router/internal/picker"
	"github.com/Audacity88/eyrie-router/internal/project"
)

func pickerAgentFixture() (*picker.LiveCatalog, project.TargetBinding, agentStatusView) {
	b := serverTargetFixture()
	o := picker.Offering{ID: b.OfferingID, Model: picker.Model{ID: b.ModelMapping.Model, Name: "Exact model", Aliases: []string{b.ConfigModel}},
		Harness: picker.Harness{ID: "codex-cli", Name: "Codex CLI"}, Surface: "cli"}
	v := agentStatusView{Name: b.RuntimeAlias, DisplayName: "Old display name", Runtime: b.Runtime,
		RuntimeInstanceID: b.RuntimeInstanceID, Alive: true, State: "idle",
		Capabilities: []agentCapabilityView{{AgentID: b.AgentID, ProjectID: b.ProjectID, OfferingID: b.OfferingID, State: "ready"}}}
	return picker.NewLiveCatalog(&picker.Catalog{Offerings: []picker.Offering{o}}), b, v
}

func pickerAgentResponse(cat *picker.LiveCatalog) *picker.Response {
	o := cat.Offerings[0].Offering
	return &picker.Response{Rankings: map[string][]picker.Pick{"quality": {{Offering: o.ID, Status: "ready"}}}, Offerings: map[string]picker.Offering{o.ID: o}}
}

func TestPickerAgentsStatesAndIdlePreference(t *testing.T) {
	cat, b, v := pickerAgentFixture()
	var bs []project.TargetBinding
	var vs []agentStatusView
	for _, state := range []string{"busy", "unreachable", "ready"} {
		bound, view := b, v
		bound.AgentID, bound.RuntimeInstanceID, bound.RuntimeAlias = state, "runtime-"+state, "alias-"+state
		view.RuntimeInstanceID, view.Name = bound.RuntimeInstanceID, bound.RuntimeAlias
		view.Capabilities = []agentCapabilityView{{AgentID: bound.AgentID, ProjectID: b.ProjectID, OfferingID: b.OfferingID, State: state}}
		if state == "busy" {
			view.State, view.Busy = "running", true
		}
		if state == "unreachable" {
			view.State, view.Alive = "offline", false
		}
		bs, vs = append(bs, bound), append(vs, view)
	}
	projectPickerAgents(cat, bs, vs)
	if len(cat.Offerings) != 1 || len(cat.LiveAgents) != 3 || len(cat.Offerings[0].LiveAgents) != 3 {
		t.Fatalf("combination duplicated or observations lost: %+v", cat)
	}
	for i, state := range []string{"ready", "busy", "unreachable"} {
		a := cat.LiveAgents[i]
		if a.State != state || a.AgentID != state || a.RuntimeInstanceID != "runtime-"+state || a.DisplayName != b.DisplayName || a.ModelName != "Exact model" || a.HarnessName != "Codex CLI" {
			t.Fatalf("state/identity/catalog label mismatch: %+v", a)
		}
	}
	if picker.LiveStatus(cat.Offerings[0], picker.Request{}) != "ready" {
		t.Fatal("idle target not preferred")
	}
	projected, err := picker.ProjectLiveResponse(pickerAgentResponse(cat), cat, picker.Request{})
	if err != nil {
		t.Fatal(err)
	}
	keep, out := projected.Rankings["quality"], projected.RuledOut
	if len(keep) != 1 || len(out) != 0 {
		t.Fatal("eligible idle target removed")
	}
	projectPickerAgents(cat, bs[:2], vs[:2])
	projected, err = picker.ProjectLiveResponse(pickerAgentResponse(cat), cat, picker.Request{})
	if err != nil {
		t.Fatal(err)
	}
	keep, out = projected.Rankings["quality"], projected.RuledOut
	if len(keep) != 0 || len(out) != 1 || picker.LiveStatus(cat.Offerings[0], picker.Request{}) != "busy" {
		t.Fatal("busy/offline target entered recommendation")
	}
}

func TestPickerAgentsRejectGuessedOrAmbiguousMappings(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		change      func(*picker.LiveCatalog, *project.TargetBinding, *[]agentStatusView)
	}{
		{"instance ID differs despite same name", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			(*vs)[0].RuntimeInstanceID = "another-runtime"
		}},
		{"project ID differs", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			(*vs)[0].Capabilities[0].ProjectID = "other-project"
		}},
		{"offering ID differs", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			(*vs)[0].Capabilities[0].OfferingID = "other-offering"
		}},
		{"missing runtime", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) { *vs = nil }},
		{"missing model", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			b.ModelMapping = project.ModelMapping{State: "unmapped"}
		}},
		{"catalog model drift", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			c.Offerings[0].Model.ID = "different-model"
		}},
		{"guessed alias", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			c.Offerings[0].Model.Aliases = nil
		}},
		{"missing catalog offering", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) { c.Offerings = nil }},
		{"duplicate catalog offering", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			c.Offerings = append(c.Offerings, c.Offerings[0])
		}},
		{"unsupported harness", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			c.Offerings[0].Harness.ID = "cursor"
		}},
		{"runtime harness mismatch", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) { b.Runtime = "zeroclaw" }},
		{"ambiguous runtime", "unmapped", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			*vs = append(*vs, (*vs)[0])
		}},
		{"track only", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			b.Origin, b.ConfigPath = "track-only", "/tmp/fixture-config"
		}},
		{"unknown execution state", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) {
			(*vs)[0].State = "unknown"
		}},
		{"busy contradicts ready", "unreachable", func(c *picker.LiveCatalog, b *project.TargetBinding, vs *[]agentStatusView) { (*vs)[0].Busy = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cat, b, v := pickerAgentFixture()
			vs := []agentStatusView{v}
			tc.change(cat, &b, &vs)
			projectPickerAgents(cat, []project.TargetBinding{b}, vs)
			if len(cat.LiveAgents) == 0 || cat.LiveAgents[0].State != tc.state || cat.LiveAgents[0].Reason == "" {
				t.Fatalf("failed closed projection: %+v", cat.LiveAgents)
			}
		})
	}
	cat, b, v := pickerAgentFixture()
	projectPickerAgents(cat, []project.TargetBinding{b, b}, []agentStatusView{v})
	if len(cat.LiveAgents) != 2 || cat.LiveAgents[0].State != "unmapped" || len(cat.Offerings[0].LiveAgents) != 0 {
		t.Fatal("duplicate binding selected")
	}
}

func TestPickerAgentsUnboundDiscoveriesNeverGuessIdentityOrModel(t *testing.T) {
	cat, _, v := pickerAgentFixture()
	v.Capabilities = []agentCapabilityView{{State: "unmapped", Reason: "target_binding_missing_or_ambiguous"}}
	projectPickerAgents(cat, nil, []agentStatusView{v})
	if len(cat.LiveAgents) != 1 {
		t.Fatal("unbound discovery hidden")
	}
	a := cat.LiveAgents[0]
	if a.State != "unmapped" || a.AgentID != "" || a.ProjectID != "" || a.OfferingID != "" || a.Model != "" || a.DisplayName != v.DisplayName || len(cat.Offerings[0].LiveAgents) != 0 {
		t.Fatalf("guessed discovery mapping: %+v", a)
	}
}

func TestPickerAgentsRoutesObserveWithoutLaunchOrStoreMutation(t *testing.T) {
	withFakePicker(t)
	t.Setenv("HOME", t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("EYRIE_CODEX_BINARY", exe)
	is, err := instance.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	ps, err := project.NewStore()
	if err != nil {
		t.Fatal(err)
	}
	p, err := ps.Create(project.CreateRequest{Name: "picker-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	eng, err := pickerEngine()
	if err != nil {
		t.Fatal(err)
	}
	eng.FastScorer = &picker.FastScorerClient{} // No scoring call when the preview surface excludes the combination.
	cat, b, _ := pickerAgentFixture()
	cat.Offerings[0].ID = "x.m@web"
	cat.Offerings[0].Dispatch = &picker.Dispatch{Mode: picker.DispatchEyrie, Adapter: "codex"}
	data, _ := json.Marshal(cat)
	if err := os.WriteFile(filepath.Join(eng.DataDir, "catalog.stub.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	b.ProjectID, b.OfferingID = p.ID, cat.Offerings[0].ID
	// Codex execution observations outlive HOME and config directories. Use a
	// fresh runtime identity so other tests and -count runs cannot supply them.
	b.RuntimeInstanceID = "picker-" + p.ID
	b.MachineID, err = os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	b.ConfigPath = filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(b.ConfigPath, []byte(`{"model":"exact-model"}`), 0600); err != nil {
		t.Fatal(err)
	}
	inst := instance.Instance{ID: b.RuntimeInstanceID, Name: b.RuntimeAlias, Framework: "codex", ConfigPath: b.ConfigPath, Status: instance.StatusRunning}
	if err := is.Save(inst); err != nil {
		t.Fatal(err)
	}
	if _, err := ps.SetTargetBindings(p.ID, p.Revision, []project.TargetBinding{b}, []project.CatalogOffering{{ID: b.OfferingID, Runtime: b.Runtime, Model: b.ModelMapping.Model, ConfigAliases: []string{b.ConfigModel}}}); err != nil {
		t.Fatal(err)
	}
	s := &Server{instanceStore: is, projectStore: ps}
	originalDir, originalRanker := eng.DataDir, eng.Ranker
	before, _ := ps.Get(p.ID)
	for _, route := range []string{"catalog", "preview", "recommend"} {
		method, body := "POST", `{"task":"write a thing"}`
		if route == "catalog" {
			method, body = "GET", ""
		}
		if route == "preview" {
			body = `{"task":"write a thing","surfaces":["web"]}`
		}
		r := httptest.NewRequest(method, "/api/picker/"+route, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		switch route {
		case "catalog":
			s.handlePickerCatalog(w, r)
		case "preview":
			s.handlePickerPreview(w, r)
		case "recommend":
			s.handlePickerRecommend(w, r)
		}
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"state":"ready"`) || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d %s", route, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), b.ConfigPath) {
			t.Fatal("config path exposed")
		}
		if route == "catalog" {
			var view pickerCatalogView
			if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
				t.Fatal(err)
			}
			if len(view.Offerings) != 1 || len(view.Offerings[0].LiveAgents) != 1 || view.Offerings[0].LiveAgents[0].AgentID != b.AgentID || view.Offerings[0].LiveAgents[0].RuntimeInstanceID != b.RuntimeInstanceID {
				t.Fatal("catalog lost the exact target combination")
			}
		} else {
			var answer picker.LiveResponse
			if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil {
				t.Fatal(err)
			}
			picks := answer.Rankings["quality"]
			if route == "recommend" && (len(picks) != 1 || picks[0].Offering != b.OfferingID || picks[0].Status != "ready" || len(answer.Offerings[b.OfferingID].LiveAgents) != 1) {
				t.Fatal("recommendation lost readiness or nested target metadata")
			}
			if route == "preview" && (len(picks) != 0 || len(answer.Offerings) != 0 || len(answer.LiveAgents) != 1) {
				t.Fatal("idle target bypassed the requested surface")
			}
		}
	}
	after, _ := ps.Get(p.ID)
	instances, _ := is.List()
	if len(instances) != 1 || instances[0].Status != inst.Status || before.Revision != after.Revision || eng.DataDir != originalDir || eng.Ranker != originalRanker || eng.Local != nil {
		t.Fatal("observation changed lifecycle, target bindings or shared engine")
	}
	loaded, err := eng.LoadLiveCatalog(context.Background(), s.pickerLiveSource())
	if err != nil || len(loaded.LiveAgents) != 1 {
		t.Fatalf("overlay missing: %v", err)
	}
}

func TestPickerAgentsRoutesRequireLoopbackPeer(t *testing.T) {
	s := &Server{projectStore: &project.Store{}}
	for _, route := range []string{"catalog", "preview", "recommend"} {
		r := httptest.NewRequest("POST", "/api/picker/"+route, strings.NewReader(`{"task":"x"}`))
		r.RemoteAddr = "192.0.2.1:1234"
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		w := httptest.NewRecorder()
		switch route {
		case "catalog":
			s.handlePickerCatalog(w, r)
		case "preview":
			s.handlePickerPreview(w, r)
		case "recommend":
			s.handlePickerRecommend(w, r)
		}
		if w.Code != 403 {
			t.Fatalf("%s allowed remote observation: %d", route, w.Code)
		}
	}
}
