package local

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// lastUsedRoute finds the provider route and model of the agent's most
// recent request. The cost ledger (state/costs.jsonl) has the model and
// timestamp but no provider; the runtime trace's parse_response row for
// the same request (same input tokens and cost, within 5 s) carries the
// zeroclaw.model_provider it went through. This is the join
// scripts/last-turn-cost.sh uses (ledger row -> trace "receive" row),
// stopping at the receive row since that already names the provider.
// Reads only file tails: the last 4 MB of the ledger, the last 32 MB of
// the two newest trace files. Returns nil, nil when the agent has no
// ledger row in that window.
func lastUsedRoute(dataDir, alias string) (*RouteUse, error) {
	state := filepath.Join(dataDir, "state")
	tail, err := readTail(filepath.Join(state, "costs.jsonl"), 4<<20)
	if err != nil {
		return nil, err
	}
	type usage struct {
		Model       string  `json:"model"`
		InputTokens int64   `json:"input_tokens"`
		CostUSD     float64 `json:"cost_usd"`
		Timestamp   string  `json:"timestamp"`
		Provider    string  `json:"provider"` // not written today; used if a later ledger adds it
	}
	var last *usage
	for _, line := range bytes.Split(tail, []byte("\n")) {
		if !bytes.Contains(line, []byte(`"`+alias+`"`)) {
			continue
		}
		var row struct {
			AgentAlias string `json:"agent_alias"`
			Usage      usage  `json:"usage"`
		}
		if json.Unmarshal(line, &row) != nil || row.AgentAlias != alias {
			continue
		}
		u := row.Usage
		last = &u
	}
	if last == nil {
		return nil, nil
	}
	out := &RouteUse{Model: last.Model, At: last.Timestamp, Provider: last.Provider}
	if out.Provider != "" {
		return out, nil
	}
	at, err := time.Parse(time.RFC3339Nano, last.Timestamp)
	if err != nil {
		return out, nil
	}
	files, _ := filepath.Glob(filepath.Join(state, "runtime-trace*.jsonl"))
	sort.Slice(files, func(i, j int) bool { return modTime(files[i]).After(modTime(files[j])) })
	if len(files) > 2 {
		files = files[:2]
	}
	for _, f := range files {
		tr, err := readTail(f, 32<<20)
		if err != nil {
			continue
		}
		if p := matchReceive(tr, alias, last.InputTokens, last.CostUSD, at); p != "" {
			out.Provider = p
			return out, nil
		}
	}
	return out, nil
}

// matchReceive scans trace lines for the parse_response row of one
// request and returns its zeroclaw.model_provider.
func matchReceive(trace []byte, alias string, input int64, cost float64, at time.Time) string {
	found := ""
	for _, line := range bytes.Split(trace, []byte("\n")) {
		if !bytes.Contains(line, []byte("parse_response.rs")) || !bytes.Contains(line, []byte("cost_usd")) {
			continue
		}
		var d struct {
			Timestamp  string         `json:"@timestamp"`
			Attributes map[string]any `json:"attributes"`
			ZeroClaw   struct {
				AgentAlias    string `json:"agent_alias"`
				ModelProvider string `json:"model_provider"`
			} `json:"zeroclaw"`
		}
		if json.Unmarshal(line, &d) != nil {
			continue
		}
		if f, _ := d.Attributes["_file"].(string); !strings.HasSuffix(f, "parse_response.rs") {
			continue // a tool call whose arguments mention the file name
		}
		if d.ZeroClaw.AgentAlias != "" && d.ZeroClaw.AgentAlias != alias {
			continue
		}
		in, ok1 := num(d.Attributes["input_tokens"])
		c, ok2 := num(d.Attributes["cost_usd"])
		t, err := time.Parse(time.RFC3339Nano, d.Timestamp)
		if !ok1 || !ok2 || err != nil {
			continue
		}
		if int64(in) == input && math.Abs(c-cost) < 1e-6 && math.Abs(t.Sub(at).Seconds()) < 5 {
			found = d.ZeroClaw.ModelProvider
		}
	}
	return found
}

// num reads a JSON number or a numeric string (the trace writes both).
func num(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	}
	return 0, false
}

func modTime(p string) time.Time {
	if fi, err := os.Stat(p); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// readTail returns up to n bytes from the end of a file, starting at a
// line boundary.
func readTail(path string, n int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	off := fi.Size() - n
	if off < 0 {
		off = 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if off > 0 {
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		} else {
			return nil, errors.New("no complete line in tail")
		}
	}
	if len(b) == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	return b, nil
}
