package cli

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Audacity88/eyrie-router/internal/bridge"
	"github.com/Audacity88/eyrie-router/internal/projectstate"
	"github.com/spf13/cobra"
)

const workBodyLimit = 200704

// workOptions contains no credential values. Keys and leases are read only
// immediately before the request and are never included in error diagnostics.
type workOptions struct {
	endpoint, keyFile, bodyFile, requestID, leaseFile, mergeAction string
	printToken                                                     bool
	version, epoch, leaseS                                         int64
	status, tag, claimant                                          string
	skillTags                                                      []string
}

func newWorkCommand() *cobra.Command {
	opt := &workOptions{}
	cmd := newStateGroup("work", "Use the shared work queue through the local bridge")
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.PersistentFlags().StringVar(&opt.endpoint, "url", fmt.Sprintf("http://127.0.0.1:%d", bridge.DefaultPort), "Loopback bridge URL")
	cmd.PersistentFlags().StringVar(&opt.keyFile, "key-file", "", "0600 agent-key file (or EYRIE_STATE_KEY_FILE / EYRIE_STATE_KEY)")
	for _, action := range []string{"list", "show", "create", "claim", "renew", "release", "submit", "gate", "block", "unblock", "merge", "done"} {
		action := action
		use, min, max := action+" PROJECT ITEM", 2, 2
		switch action {
		case "list", "create":
			use, min, max = action+" PROJECT", 1, 1
		case "claim":
			use, min, max = "claim PROJECT [ITEM]", 1, 2
		case "gate":
			use, min, max = "gate PROJECT ITEM GATE", 3, 3
		}
		child := &cobra.Command{Use: use, Short: "Queue " + action, Args: cobra.RangeArgs(min, max), SilenceErrors: true, SilenceUsage: true,
			RunE: func(c *cobra.Command, args []string) error { return opt.run(c, action, args) }}
		if action == "list" {
			child.Flags().StringVar(&opt.status, "status", "", "Filter by status")
			child.Flags().StringVar(&opt.tag, "tag", "", "Filter by skill tag")
			child.Flags().StringVar(&opt.claimant, "claimant", "", "Filter by claimant")
		} else if action != "show" {
			child.Flags().StringVar(&opt.requestID, "request-id", "", "Stable request ID, reused only for the exact same operation")
			child.Flags().StringVar(&opt.bodyFile, "body", "", "JSON object file, or - for stdin")
			if action != "create" && action != "claim" && action != "renew" && action != "release" && action != "submit" {
				child.Flags().Int64Var(&opt.version, "if-match", 0, "Item version from show (required)")
			}
			if action == "claim" || action == "renew" || action == "release" || action == "submit" || action == "block" {
				child.Flags().StringVar(&opt.leaseFile, "lease-file", "", "0600 lease-token file")
			}
			if action == "claim" {
				child.Flags().BoolVar(&opt.printToken, "print-token", false, "Explicitly print a new claim token once, before the request")
				child.Flags().StringSliceVar(&opt.skillTags, "skill-tag", nil, "Required skill tags for next claim")
			}
			if action == "renew" || action == "release" || action == "submit" || action == "block" {
				child.Flags().Int64Var(&opt.epoch, "epoch", 0, "Claim epoch (required)")
			}
			if action == "claim" || action == "renew" {
				child.Flags().Int64Var(&opt.leaseS, "lease-s", 0, "Requested lease duration in seconds")
			}
			if action == "merge" {
				child.Flags().StringVar(&opt.mergeAction, "action", "record", "Merge dispatch action: begin, record, or abort")
			}
		}
		cmd.AddCommand(child)
	}
	return cmd
}

func workURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("work: URL must be a loopback HTTP origin")
	}
	ip := net.ParseIP(u.Hostname())
	// Literal loopback addresses avoid DNS changes and proxy forwarding.
	if ip == nil || !ip.IsLoopback() || u.Port() == "" {
		return nil, errors.New("work: URL must use a literal loopback address and port")
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return nil, errors.New("work: invalid loopback port")
	}
	return u, nil
}

func readWorkSecret(path string) (string, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return "", errors.New("work: cannot open private credential file")
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 {
		return "", errors.New("work: credential file must be a regular 0600 file")
	}
	data, err := io.ReadAll(io.LimitReader(f, 257))
	if err != nil || len(data) > 256 {
		return "", errors.New("work: cannot read private credential file")
	}
	return strings.TrimSpace(string(data)), nil
}

func validWorkToken(value, prefix string) bool {
	if !strings.HasPrefix(value, prefix) {
		return false
	}
	encoded := strings.TrimPrefix(value, prefix)
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	return err == nil && len(raw) == 32 && base64.RawURLEncoding.EncodeToString(raw) == encoded
}

func (o *workOptions) key() (string, error) {
	path := o.keyFile
	if path == "" {
		path = os.Getenv("EYRIE_STATE_KEY_FILE")
	}
	key := os.Getenv("EYRIE_STATE_KEY")
	if path != "" {
		var err error
		key, err = readWorkSecret(path)
		if err != nil {
			return "", err
		}
	}
	if !validWorkToken(key, "eys_") {
		return "", errors.New("work: supply a valid private agent key")
	}
	return key, nil
}

func readWorkBody(c *cobra.Command, path string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage)
	if path == "" {
		return out, nil
	}
	var r io.Reader = c.InOrStdin()
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, errors.New("work: cannot read JSON body file")
		}
		defer f.Close()
		r = f
	}
	data, err := io.ReadAll(io.LimitReader(r, workBodyLimit+1))
	if err != nil || len(data) > workBodyLimit {
		return nil, errors.New("work: JSON body exceeds limit or could not be read")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) {
		return nil, errors.New("work: body must be one JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	if dec.Decode(&out) != nil || dec.Decode(new(any)) != io.EOF || out == nil {
		return nil, errors.New("work: body must be one JSON object")
	}
	for field := range out {
		if strings.EqualFold(field, "actor") || strings.EqualFold(field, "from") || strings.EqualFold(field, "lease_token") || strings.EqualFold(field, "request_id") {
			return nil, errors.New("work: identity, lease and request fields must use their dedicated options")
		}
	}
	return out, nil
}

func putWorkField(body map[string]json.RawMessage, name string, value any) {
	body[name], _ = json.Marshal(value)
}

func (o *workOptions) lease(c *cobra.Command, claim bool) (string, error) {
	if !claim {
		if o.leaseFile == "" {
			return "", errors.New("work: --lease-file is required")
		}
		token, err := readWorkSecret(o.leaseFile)
		if err != nil {
			return "", err
		}
		if !validWorkToken(token, "eyl_") {
			return "", errors.New("work: invalid lease-token file")
		}
		return token, nil
	}
	if o.printToken == (o.leaseFile != "") {
		return "", errors.New("work: choose exactly one of --lease-file or --print-token")
	}
	if o.leaseFile != "" {
		// A prior claim may have committed with a lost response. The caller must
		// retain --request-id and the body when reusing this token file.
		if _, err := os.Lstat(o.leaseFile); err == nil {
			token, err := readWorkSecret(o.leaseFile)
			if err != nil {
				return "", err
			}
			if !validWorkToken(token, "eyl_") {
				return "", errors.New("work: invalid lease-token file")
			}
			return token, nil
		} else if !os.IsNotExist(err) {
			return "", errors.New("work: cannot inspect lease-token file")
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", errors.New("work: could not generate lease token")
	}
	token := "eyl_" + base64.RawURLEncoding.EncodeToString(raw)
	if o.printToken {
		if _, err := fmt.Fprintln(c.OutOrStdout(), token); err != nil {
			return "", errors.New("work: could not write lease token")
		}
		return token, nil
	}
	f, err := os.OpenFile(o.leaseFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", errors.New("work: cannot create private lease-token file")
	}
	_, writeErr := io.WriteString(f, token+"\n")
	if writeErr == nil {
		writeErr = f.Sync()
	}
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		return "", errors.New("work: could not save lease token")
	}
	return token, nil
}

func (o *workOptions) run(c *cobra.Command, action string, args []string) error {
	endpoint, err := workURL(o.endpoint)
	if err != nil {
		return err
	}
	for _, id := range args {
		if err := projectstate.ValidateID(id); err != nil {
			return errors.New("work: invalid project, item or gate ID")
		}
	}
	key, err := o.key()
	if err != nil {
		return err
	}
	path := "/bridge/v1/state/projects/" + url.PathEscape(args[0]) + "/work"
	method := http.MethodPost
	query := url.Values{}
	var body map[string]json.RawMessage
	var lease string
	switch action {
	case "list":
		method = http.MethodGet
		if o.status != "" {
			query.Set("status", o.status)
		}
		if o.tag != "" {
			query.Set("tag", o.tag)
		}
		if o.claimant != "" {
			query.Set("claimant", o.claimant)
		}
	case "show":
		method = http.MethodGet
		path += "/" + url.PathEscape(args[1]) + "/detail"
	default:
		if o.requestID == "" || len(o.requestID) > 64 {
			return errors.New("work: --request-id of 1..64 bytes is required")
		}
		body, err = readWorkBody(c, o.bodyFile)
		if err != nil {
			return err
		}
		putWorkField(body, "request_id", o.requestID)
		if action == "claim" {
			path += "/claim"
			if len(args) == 2 {
				putWorkField(body, "item_id", args[1])
			}
			if len(o.skillTags) > 0 {
				putWorkField(body, "skill_tags", o.skillTags)
			}
		} else if action != "create" {
			path += "/" + url.PathEscape(args[1]) + "/" + action
			if action == "gate" {
				path = strings.TrimSuffix(path, "gate") + "gates/" + url.PathEscape(args[2])
			}
			if action == "merge" {
				switch o.mergeAction {
				case "begin":
					path += "/begin"
				case "record":
				case "abort":
					path += "/abort"
				default:
					return errors.New("work: --action must be begin, record, or abort")
				}
			}
		}
		if action == "claim" || action == "renew" || action == "release" || action == "submit" || action == "block" && (o.leaseFile != "" || o.epoch > 0) {
			if action != "claim" && o.epoch < 1 {
				return errors.New("work: --epoch is required")
			}
			lease, err = o.lease(c, action == "claim")
			if err != nil {
				return err
			}
			putWorkField(body, "lease_token", lease)
			if action != "claim" {
				putWorkField(body, "epoch", o.epoch)
			}
			if (action == "claim" || action == "renew") && o.leaseS != 0 {
				putWorkField(body, "lease_s", o.leaseS)
			}
		} else if action != "create" && o.version < 1 {
			return errors.New("work: --if-match item version is required")
		}
	}
	endpoint.Path = path
	endpoint.RawQuery = query.Encode()
	var data []byte
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil || len(data) > workBodyLimit {
			return errors.New("work: JSON body exceeds limit")
		}
	}
	req, err := http.NewRequestWithContext(c.Context(), method, endpoint.String(), bytes.NewReader(data))
	if err != nil {
		return errors.New("work: could not construct request")
	}
	req.Header.Set("Authorization", "Bearer "+key)
	if method != http.MethodGet {
		req.Header.Set("Content-Type", "application/json")
	}
	if o.version > 0 {
		req.Header.Set("If-Match", fmt.Sprintf(`"w%d"`, o.version))
	}
	// No environment proxy and no redirect can send an agent key beyond loopback.
	client := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	response, err := client.Do(req)
	if err != nil {
		return errors.New("work: local bridge request failed; retry the exact request ID and body if the outcome is unknown")
	}
	defer response.Body.Close()
	result, err := io.ReadAll(io.LimitReader(response.Body, 16*1024*1024+1))
	if err != nil || len(result) > 16*1024*1024 {
		return errors.New("work: bridge response was incomplete or too large")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var fail struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(result, &fail) != nil || !regexp.MustCompile(`^[a-z_]{1,40}$`).MatchString(fail.Error) {
			return fmt.Errorf("work: bridge HTTP %d", response.StatusCode)
		}
		return fmt.Errorf("work: %s (HTTP %d)", fail.Error, response.StatusCode)
	}
	// Never reflect credentials even if a broken local peer includes one.
	if bytes.Contains(result, []byte(key)) || lease != "" && bytes.Contains(result, []byte(lease)) {
		return errors.New("work: bridge response contained credential material")
	}
	if !json.Valid(result) {
		return errors.New("work: bridge returned invalid JSON")
	}
	_, err = c.OutOrStdout().Write(append(bytes.TrimSpace(result), '\n'))
	if err != nil {
		return errors.New("work: could not write response")
	}
	return nil
}
