package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func workTestCredential(t *testing.T, prefix string) string {
	t.Helper()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(raw)
}

func runWorkCLI(t *testing.T, input string, args ...string) (string, string, error) {
	t.Helper()
	cmd := newWorkCommand()
	var out, warnings bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&warnings)
	cmd.SetIn(strings.NewReader(input))
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), warnings.String(), err
}

func TestWorkCLI(t *testing.T) {
	key := workTestCredential(t, "eys_")
	t.Setenv("EYRIE_STATE_KEY", key)
	t.Setenv("EYRIE_STATE_KEY_FILE", "")
	var calls int
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing agent authentication")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet {
			if r.URL.Path != "/bridge/v1/state/projects/demo/work" && r.URL.Path != "/bridge/v1/state/projects/demo/work/card/detail" && r.URL.Path != "/bridge/v1/state/projects/demo/work/claim/detail" && r.URL.Path != "/bridge/v1/state/projects/demo/work/events/detail" {
				t.Error("wrong read route")
			}
			fmt.Fprintln(w, `{"item":{"id":"card","version":3},"items":[]}`)
			return
		}
		var body map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error("invalid body")
		}
		var requestID string
		json.Unmarshal(body["request_id"], &requestID)
		if requestID == "" {
			t.Error("missing idempotency ID")
		}
		switch r.URL.Path {
		case "/bridge/v1/state/projects/demo/work/claim":
			var got string
			json.Unmarshal(body["lease_token"], &got)
			if !validWorkToken(got, "eyl_") {
				t.Error("claim token is not generated correctly")
			}
			if token != "" && got != token {
				t.Error("lost-response retry changed token")
			}
			token = got
		case "/bridge/v1/state/projects/demo/work/card/renew", "/bridge/v1/state/projects/demo/work/card/release", "/bridge/v1/state/projects/demo/work/card/submit":
			var got string
			var epoch int64
			json.Unmarshal(body["lease_token"], &got)
			json.Unmarshal(body["epoch"], &epoch)
			if got != token || epoch != 2 {
				t.Error("holder fields differ from claim")
			}
		default:
			if body["lease_token"] != nil {
				var got string
				var epoch int64
				json.Unmarshal(body["lease_token"], &got)
				json.Unmarshal(body["epoch"], &epoch)
				if got != token || epoch != 2 {
					t.Error("holder block fields differ from claim")
				}
			} else if r.URL.Path != "/bridge/v1/state/projects/demo/work" && r.Header.Get("If-Match") != `"w3"` {
				t.Error("missing item precondition")
			}
		}
		fmt.Fprintln(w, `{"item":{"id":"card","epoch":2,"version":3}}`)
	}))
	defer srv.Close()
	leaseFile := filepath.Join(t.TempDir(), "lease")
	cases := [][]string{
		{"list", "demo", "--status", "open", "--tag", "lane", "--claimant", "worker"},
		{"show", "demo", "card"},
		{"show", "demo", "claim"},
		{"show", "demo", "events"},
		{"create", "demo", "--request-id", "create", "--body", "-"},
		{"claim", "demo", "card", "--request-id", "claim", "--lease-file", leaseFile},
		{"claim", "demo", "card", "--request-id", "claim", "--lease-file", leaseFile},
		{"renew", "demo", "card", "--request-id", "renew", "--lease-file", leaseFile, "--epoch", "2", "--lease-s", "600"},
		{"release", "demo", "card", "--request-id", "release", "--lease-file", leaseFile, "--epoch", "2"},
		{"submit", "demo", "card", "--request-id", "submit", "--lease-file", leaseFile, "--epoch", "2", "--body", "-"},
		{"gate", "demo", "card", "tests", "--request-id", "gate", "--if-match", "3", "--body", "-"},
		{"block", "demo", "card", "--request-id", "block", "--if-match", "3", "--body", "-"},
		{"block", "demo", "card", "--request-id", "holder-block", "--epoch", "2", "--lease-file", leaseFile, "--body", "-"},
		{"unblock", "demo", "card", "--request-id", "unblock", "--if-match", "3"},
		{"merge", "demo", "card", "--action", "begin", "--request-id", "begin", "--if-match", "3", "--body", "-"},
		{"merge", "demo", "card", "--action", "record", "--request-id", "merge", "--if-match", "3", "--body", "-"},
		{"merge", "demo", "card", "--action", "abort", "--request-id", "abort", "--if-match", "3", "--body", "-"},
		{"done", "demo", "card", "--request-id", "done", "--if-match", "3"},
	}
	for _, args := range cases {
		out, warnings, err := runWorkCLI(t, `{"detail":"report"}`, append([]string{"--url", srv.URL}, args...)...)
		if err != nil {
			t.Fatalf("%s: %v", args[0], err)
		}
		if warnings != "" || !json.Valid([]byte(out)) || strings.Contains(out, key) || token != "" && strings.Contains(out, token) {
			t.Fatal("credential exposed or malformed CLI output")
		}
	}
	if calls != len(cases) {
		t.Fatal("some commands skipped HTTP")
	}
	st, err := os.Stat(leaseFile)
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("claim token file is not 0600")
	}
	data, err := os.ReadFile(leaseFile)
	if err != nil || strings.TrimSpace(string(data)) != token {
		t.Fatal("claim token was not persisted")
	}
}

func TestWorkCLIRefusesUnsafeEndpointsAndCredentials(t *testing.T) {
	key := workTestCredential(t, "eys_")
	t.Setenv("EYRIE_STATE_KEY", key)
	t.Setenv("EYRIE_STATE_KEY_FILE", "")
	for _, endpoint := range []string{"http://example.com:7201", "http://127.0.0.1:7201/path", "http://localhost:7201", "http://127.0.0.1:7201?key=secret", "http://user@127.0.0.1:7201", "https://127.0.0.1:7201"} {
		out, warnings, err := runWorkCLI(t, "", "--url", endpoint, "list", "demo")
		if err == nil || strings.Contains(out+warnings+err.Error(), key) {
			t.Fatal("unsafe endpoint or key disclosure")
		}
	}
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(key), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runWorkCLI(t, "", "--key-file", path, "list", "demo"); err == nil {
		t.Fatal("accepted public key file")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := path + "-link"
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runWorkCLI(t, "", "--key-file", link, "list", "demo"); err == nil {
		t.Fatal("accepted symlink credential")
	}
}

func TestWorkCLIExplicitTokenOutputAndErrorRedaction(t *testing.T) {
	key := workTestCredential(t, "eys_")
	t.Setenv("EYRIE_STATE_KEY", key)
	t.Setenv("EYRIE_STATE_KEY_FILE", "")
	var token string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct {
			Token string `json:"lease_token"`
		}
		json.NewDecoder(r.Body).Decode(&b)
		token = b.Token
		w.WriteHeader(http.StatusConflict)
		// Raw error text from a peer must not leak a key or a lease.
		fmt.Fprint(w, key+token)
	}))
	defer srv.Close()
	out, warnings, err := runWorkCLI(t, "", "--url", srv.URL, "claim", "demo", "--request-id", "claim-once", "--print-token")
	if err == nil || !validWorkToken(strings.TrimSpace(out), "eyl_") || strings.Count(out, token) != 1 || strings.Contains(warnings+err.Error(), token) || strings.Contains(out+warnings+err.Error(), key) {
		t.Fatal("explicit claim token output or error redaction failed")
	}
	before := token
	out, warnings, err = runWorkCLI(t, `{"actor":"forged"}`, "--url", srv.URL, "create", "demo", "--request-id", "forged", "--body", "-")
	if err == nil || out != "" || warnings != "" || token != before {
		t.Fatal("forged body reached bridge")
	}
	for _, args := range [][]string{
		{"create", "demo"},
		{"claim", "demo", "--request-id", "missing-output"},
		{"renew", "demo", "card", "--request-id", "missing-epoch"},
		{"block", "demo", "card", "--request-id", "missing-version"},
	} {
		if _, _, err := runWorkCLI(t, "", append([]string{"--url", srv.URL}, args...)...); err == nil {
			t.Fatal("missing required option accepted")
		}
	}
}

func TestWorkCLICommandRegistered(t *testing.T) {
	cmd, args, err := rootCmd.Find([]string{"work", "show"})
	if err != nil || cmd.Name() != "show" || len(args) != 0 {
		t.Fatal("work command not registered")
	}
}
