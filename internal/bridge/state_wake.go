package bridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"golang.org/x/sys/unix"
)

const maxStateWakeFile = 1 << 20

var (
	ErrStateWakeFile = errors.New("state wake: invalid or insecure wake-urls file")
	ErrStateWakeRef  = errors.New("state wake: reference unavailable")
)

type stateWakeEndpoint struct {
	URL string `json:"url"`
	Key string `json:"key"`
}

// StateWakeSender resolves opaque references only in memory. URLs and keys
// never enter projectstate, its outbox, or the access log.
type StateWakeSender struct {
	endpoints map[string]stateWakeEndpoint
	Client    *http.Client
}

// DefaultStateWakePath does not create or modify the private configuration.
func DefaultStateWakePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", ErrStateWakeFile
	}
	return filepath.Join(home, ".eyrie", "state", "wake-urls.json"), nil
}

func validStateWakeRef(ref string) bool {
	return projectstate.ValidateWakeRef(ref) == nil
}

func validStateWakeEndpoint(endpoint stateWakeEndpoint) bool {
	u, err := url.Parse(endpoint.URL)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
	} else if strings.HasSuffix(u.Host, ":") {
		return false
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	if len(endpoint.Key) == 0 || len(endpoint.Key) > 4096 || strings.TrimSpace(endpoint.Key) != endpoint.Key {
		return false
	}
	for _, c := range endpoint.Key {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

func stateWakeFileSecure(st *unix.Stat_t, uid uint32) bool {
	return st.Mode&unix.S_IFMT == unix.S_IFREG && st.Mode&0o7777 == 0o600 && st.Uid == uid
}

// openStateWakeFile pins each resolved parent directory with openat. The
// final O_NOFOLLOW refuses symlinks, and O_NONBLOCK avoids hanging on a FIFO.
// All refusals use a constant diagnostic, including paths containing secrets.
func openStateWakeFile(path string) (*os.File, error) {
	dir, base := ".", path
	if i := strings.LastIndexByte(path, filepath.Separator); i >= 0 {
		dir, base = path[:i], path[i+1:]
		if dir == "" {
			dir = string(filepath.Separator)
		}
	}
	if base == "" || base == "." || base == ".." {
		return nil, ErrStateWakeFile
	}
	real, err := filepath.EvalSymlinks(dir)
	if err == nil {
		real, err = filepath.Abs(real)
	}
	if os.IsNotExist(err) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, ErrStateWakeFile
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, ErrStateWakeFile
	}
	defer func() { _ = unix.Close(fd) }()
	uid := uint32(os.Getuid())
	for _, part := range strings.Split(strings.TrimPrefix(real, "/"), "/") {
		if part == "" {
			continue
		}
		next, err := unix.Openat(fd, part, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return nil, ErrStateWakeFile
		}
		_ = unix.Close(fd)
		fd = next
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil || st.Uid != 0 && st.Uid != uid || st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0 {
			return nil, ErrStateWakeFile
		}
	}
	fileFD, err := unix.Openat(fd, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, ErrStateWakeFile
	}
	f := os.NewFile(uintptr(fileFD), "wake-urls.json")
	var st unix.Stat_t
	if unix.Fstat(fileFD, &st) != nil || !stateWakeFileSecure(&st, uid) || st.Size > maxStateWakeFile {
		_ = f.Close()
		return nil, ErrStateWakeFile
	}
	return f, nil
}

// LoadStateWakeSender reads a bounded, strict JSON object from the private
// file. It does not create, chmod, follow the final symlink, or print it.
func LoadStateWakeSender(path string) (*StateWakeSender, error) {
	f, err := openStateWakeFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxStateWakeFile+1))
	if err != nil || len(body) > maxStateWakeFile || !utf8.Valid(body) {
		return nil, ErrStateWakeFile
	}
	d := json.NewDecoder(strings.NewReader(string(body)))
	d.DisallowUnknownFields()
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return nil, ErrStateWakeFile
	}
	endpoints := make(map[string]stateWakeEndpoint)
	for d.More() {
		token, err := d.Token()
		ref, ok := token.(string)
		if err != nil || !ok || !validStateWakeRef(ref) {
			return nil, ErrStateWakeFile
		}
		if _, exists := endpoints[ref]; exists {
			return nil, ErrStateWakeFile
		}
		endpoint, err := decodeStateWakeEndpoint(d)
		if err != nil || !validStateWakeEndpoint(endpoint) {
			return nil, ErrStateWakeFile
		}
		endpoints[ref] = endpoint
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || d.Decode(new(any)) != io.EOF {
		return nil, ErrStateWakeFile
	}
	return &StateWakeSender{endpoints: endpoints}, nil
}

// Decode fields individually to refuse duplicate URL/key fields, unknown
// fields, non-string values, and JSON's case-insensitive struct matching.
func decodeStateWakeEndpoint(d *json.Decoder) (stateWakeEndpoint, error) {
	var endpoint stateWakeEndpoint
	start, err := d.Token()
	if err != nil || start != json.Delim('{') {
		return endpoint, ErrStateWakeFile
	}
	seen := map[string]bool{}
	for d.More() {
		token, err := d.Token()
		field, ok := token.(string)
		if err != nil || !ok || seen[field] || field != "url" && field != "key" {
			return endpoint, ErrStateWakeFile
		}
		seen[field] = true
		var value string
		if d.Decode(&value) != nil {
			return endpoint, ErrStateWakeFile
		}
		if field == "url" {
			endpoint.URL = value
		} else {
			endpoint.Key = value
		}
	}
	if end, err := d.Token(); err != nil || end != json.Delim('}') || len(seen) != 2 {
		return endpoint, ErrStateWakeFile
	}
	return endpoint, nil
}

// SendStateWake performs one Waker attempt. The notifier persists attempt
// counts, retry deadlines and leases, so a restart resumes the same message.
func (s *StateWakeSender) SendStateWake(ctx context.Context, ref string, payload projectstate.StateWakePayload) error {
	endpoint, ok := s.endpoints[ref]
	if !ok {
		return ErrStateWakeRef
	}
	w := Waker{URL: endpoint.URL, Key: endpoint.Key, Client: s.Client}
	return w.sendOnce(ctx, payload)
}

// StartStateNotifier is off when the wake file is absent. The caller enables
// it only inside the existing bridge service when shared state is enabled.
// stop waits for every in-flight request before the caller closes the store.
func StartStateNotifier(ctx context.Context, store *projectstate.Store, path string, opts projectstate.NotifyOptions) (func(), error) {
	sender, err := LoadStateWakeSender(path)
	if errors.Is(err, ErrNotConfigured) {
		return func() {}, nil
	}
	if err != nil {
		return nil, err
	}
	if store == nil {
		return nil, errors.New("state wake: store unavailable")
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := projectstate.NewNotifier(store, sender, opts).Run(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("bridge state notifier stopped", "reason", "worker failed")
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { cancel(); <-done }) }, nil
}
