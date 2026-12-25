package picker

import "fmt"

// Dispatch rules (picker).
//
//   - eyrie: Eyrie has an adapter in internal/adapter that can start a
//     session in this harness. Only harnesses in EyrieAdapters qualify, and
//     the catalog's adapter name must match. Starting a run from a pick is
//     picker (approval-gated); until then the badge names the adapter and
//     the UI offers no Run action.
//   - handoff: a hosted web app; the person takes the task there. Eyrie
//     does not run it or see the result.
//   - manual: everything else (desktop apps, CLIs and IDEs without an
//     Eyrie adapter, APIs, local runtimes). Also the default.
//
// A catalog entry that claims more than this is downgraded, never trusted:
// a missing or unimplemented adapter is never shown as runnable by Eyrie.

// EyrieAdapters maps catalog harness ids to the internal/adapter
// implementation that drives them. Add an entry only with the adapter.
var EyrieAdapters = map[string]string{
	"codex-cli": "codex",        // internal/adapter/codex.go (Codex app-server)
	"zeroclaw":  "zeroclaw-acp", // internal/adapter/zeroclaw_acp.go (daemon socket)
}

// normaliseDispatch fills a missing dispatch with manual and corrects one
// the rules above do not allow. It returns why it changed a stated value
// ("" when the stated value stands or none was stated).
func normaliseDispatch(o *Offering) string {
	if o.Dispatch == nil {
		o.Dispatch = &Dispatch{Mode: DispatchManual}
		return ""
	}
	d := *o.Dispatch
	o.Dispatch = &d
	switch d.Mode {
	case DispatchEyrie:
		want, ok := EyrieAdapters[o.Harness.ID]
		if !ok {
			*o.Dispatch = Dispatch{Mode: DispatchManual, Note: "No Eyrie adapter for " + o.Harness.Name + " yet."}
			return fmt.Sprintf("eyrie claimed for harness %q, which has no Eyrie adapter", o.Harness.ID)
		}
		if d.Adapter != want {
			*o.Dispatch = Dispatch{Mode: DispatchManual, Note: "No Eyrie adapter for " + o.Harness.Name + " yet."}
			return fmt.Sprintf("eyrie adapter %q does not match %q for harness %q", d.Adapter, want, o.Harness.ID)
		}
	case DispatchHandoff:
		if o.Surface != "web" {
			*o.Dispatch = Dispatch{Mode: DispatchManual, Note: d.Note}
			return fmt.Sprintf("handoff on surface %q; handoff is for hosted web apps", o.Surface)
		}
		o.Dispatch.Adapter = ""
	case DispatchManual:
		o.Dispatch.Adapter = ""
	default:
		*o.Dispatch = Dispatch{Mode: DispatchManual}
		return fmt.Sprintf("unknown dispatch mode %q", d.Mode)
	}
	return ""
}
