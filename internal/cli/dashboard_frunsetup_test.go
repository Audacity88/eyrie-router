package cli

import (
	"bytes"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFRUNSetupDashboardFlags(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".eyrie")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.toml")
	original := []byte("[dashboard]\nhost = 'localhost'\nport = 17381\nopen_browser = true\n")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		args []string
		host string
		port int
		bad  bool
	}{
		{"configured", nil, "localhost", 17381, false},
		{"override", []string{"--port", "17382", "--host", "127.0.0.1", "--no-open"}, "127.0.0.1", 17382, false},
		{"host only", []string{"--host", "0.0.0.0"}, "0.0.0.0", 17381, false},
		{"min", []string{"--port", "1"}, "localhost", 1, false},
		{"max", []string{"--port", "65535"}, "localhost", 65535, false},
		{"zero", []string{"--port", "0"}, "", 0, true},
		{"negative", []string{"--port=-1"}, "", 0, true},
		{"too high", []string{"--port", "65536"}, "", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDashboardCommand()
			if err := cmd.ParseFlags(tc.args); err != nil {
				t.Fatal(err)
			}
			cfg, err := dashboardConfig(cmd)
			if tc.bad {
				if err == nil || !strings.Contains(err.Error(), "1 and 65535") {
					t.Fatalf("invalid port: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Dashboard.Host != tc.host || cfg.Dashboard.Port != tc.port || !cfg.Dashboard.OpenBrowser {
				t.Fatalf("config = %+v", cfg.Dashboard)
			}
		})
	}
	cmd := newDashboardCommand()
	if err := cmd.ParseFlags([]string{"--port", "abc"}); err == nil {
		t.Fatal("noninteger port accepted")
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("config file changed: %v", err)
	}
}

func TestFRUNSetupDashboardExistingPrintsURL(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/agents" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--port", port}, {"--port", port, "--no-open"}} {
		cmd := newDashboardCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		if err := cmd.ParseFlags(args); err != nil {
			t.Fatal(err)
		}
		if err := runDashboard(cmd, nil); err != nil {
			t.Fatal(err)
		}
		want := "Eyrie dashboard running at " + srv.URL + "\n"
		if out.String() != want {
			t.Fatalf("output = %q; want %q", out.String(), want)
		}
	}
}

func TestFRUNSetupDashboardStartupLine(t *testing.T) {
	for _, noOpen := range []bool{false, true} {
		cmd := newDashboardCommand()
		if err := cmd.ParseFlags([]string{"--no-open=" + strconv.FormatBool(noOpen)}); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		cmd.SetOut(&out)
		printDashboardURL(cmd, "http://127.0.0.1:17300")
		if out.String() != "Eyrie dashboard running at http://127.0.0.1:17300\n" {
			t.Fatalf("output = %q", out.String())
		}
	}
}
