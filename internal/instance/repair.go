package instance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Audacity88/eyrie-router/internal/adapter"
	"github.com/Audacity88/eyrie-router/internal/config"
	"github.com/Audacity88/eyrie-router/internal/fileutil"
)

// RepairOptions controls repair. A running daemon cannot be overridden.
type RepairOptions struct {
	RewriteKey bool      // replace a provider key that is already set
	Keys       KeySource // nil uses Eyrie's vault
	Now        time.Time // backup timestamp; zero uses time.Now()
}

// RepairReport contains paths and change descriptions, never provider keys or
// raw binary output. Partial repairs report completed steps and retain backups.
type RepairReport struct {
	Instance string
	Binary   string
	Version  string
	Backups  []string
	Changes  []string
	Notes    []string
}

// Injectable process inspection keeps fixture tests away from the host's daemons.
var zeroClawProcesses = func(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "args=").Output()
	return string(out), err
}

func zeroClawDaemonRunning(ctx context.Context, configPath string) (bool, error) {
	dir := filepath.Dir(configPath)
	dirs := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dir {
		dirs = append(dirs, resolved)
	}
	out, err := zeroClawProcesses(ctx)
	if err != nil {
		return false, errors.New("cannot verify daemon is stopped; process inspection failed")
	}
	daemon := regexp.MustCompile(`(^|\s)daemon(\s|$)`)
	for _, line := range strings.Split(out, "\n") {
		if !daemon.MatchString(line) {
			continue
		}
		for _, d := range dirs {
			// ps does not preserve argv boundaries. Accept both quoted and unquoted
			// paths, including spaces, and conservatively treat a match as running.
			arg := regexp.MustCompile(`(^|\s)--config-dir(?:=|\s+)["']?` + fileutil.InstanceDirPattern(d) + `["']?(\s|$)`)
			if arg.MatchString(line) {
				return true, nil
			}
		}
	}
	return false, nil
}

// RepairZeroClaw ports the reviewed zc-instances repair sequence. It backs up
// config and metadata, fixes a stamped pre-V3 body, delegates migration and
// encryption to one pinned executable, and follows the migrated workspace.
// No lifecycle actions or cleanup run here. Operator must authorize real repair.
func RepairZeroClaw(ctx context.Context, store *Store, inst *Instance, opts RepairOptions) (*RepairReport, error) {
	if store == nil || inst == nil {
		return nil, errors.New("repair requires an instance store and instance")
	}
	dir := store.Dir(inst.ID)
	if dir == "" {
		return nil, errors.New("invalid instance ID")
	}
	if st, err := os.Lstat(dir); err != nil || st.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("repair requires an existing managed directory without symlinks")
	}
	release, err := fileutil.LockInstance(ctx, filepath.Join(dir, "config.toml"))
	if err != nil {
		return nil, err
	}
	defer release()
	// Reload persisted lifecycle state instead of trusting a stale caller copy.
	saved, err := store.Get(inst.ID)
	if err != nil {
		return nil, err
	}
	if saved.Framework != adapter.FrameworkZeroClaw {
		return nil, errors.New("repair handles zeroclaw instances only")
	}
	rep := &RepairReport{Instance: saved.Name}
	if saved.Status == StatusRunning || saved.Status == StatusStarting || saved.PID > 0 {
		return rep, errors.New("instance daemon is running or starting; stop it before repair")
	}
	configPath := config.ExpandHome(saved.ConfigPath)
	if saved.ID != inst.ID {
		return rep, errors.New("instance metadata ID does not match its directory")
	}
	// Repair only the managed config; metadata cannot point repair elsewhere.
	if filepath.Clean(configPath) != filepath.Join(dir, "config.toml") {
		return rep, errors.New("repair requires the managed instance config path")
	}
	for _, path := range []string{dir, configPath, filepath.Join(dir, "instance.json")} {
		st, err := os.Lstat(path)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			return rep, errors.New("repair requires existing managed paths without symlinks")
		}
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	running, err := zeroClawDaemonRunning(pctx, configPath)
	cancel()
	if err != nil {
		return rep, err
	}
	if running {
		return rep, errors.New("instance daemon is running; stop it before repair")
	}
	pctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	z, err := newZeroClawRuntime(pctx, dir)
	cancel()
	if err != nil {
		return rep, err
	}
	rep.Binary, rep.Version = z.binary, z.version
	cfg, err := readTOMLMap(configPath)
	if err != nil {
		return rep, err
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	stamp := now.Format("20060102T150405.000000000")
	for _, src := range []string{configPath, filepath.Join(dir, "instance.json")} {
		dst := src + ".bak." + stamp
		if err := backupInstanceFile(src, dst); err != nil {
			return rep, fmt.Errorf("backup failed: %w", err)
		}
		rep.Backups = append(rep.Backups, dst)
	}
	tokensBefore := pairedTokenCount(cfg)
	writeFixes := func() error {
		changes := append(fixZeroClawConfigMap(cfg), fixZeroClawDefaults(cfg)...)
		if len(changes) == 0 {
			return nil
		}
		if err := config.WriteTOMLAtomic(configPath, cfg); err != nil {
			return errors.New("writing repaired config failed")
		}
		rep.Changes = append(rep.Changes, changes...)
		return nil
	}
	if err := writeFixes(); err != nil {
		return rep, err
	}
	if !isZeroClawV3(cfg) {
		if err := z.migrate(ctx, dir); err != nil {
			return rep, err
		}
		cfg, err = readTOMLMap(configPath)
		if err != nil {
			return rep, err
		}
		if !isZeroClawV3(cfg) {
			return rep, errors.New("zeroclaw config migrate did not produce a V3 body")
		}
		rep.Changes = append(rep.Changes, "zeroclaw config migrate: V3 layout")
		if err := writeFixes(); err != nil {
			return rep, err
		}
	}
	if pairedTokenCount(cfg) != tokensBefore {
		rep.Notes = append(rep.Notes, "gateway pairing changed during migration; pairing must be renewed before use")
	} else if tokensBefore > 0 {
		rep.Notes = append(rep.Notes, "gateway pairing kept")
	}
	// Follow a workspace moved by migration even if key delivery needs a retry.
	if workspace := zeroClawWorkspace(saved, cfg); workspace != saved.WorkspacePath {
		saved, err = store.updateWorkspacePath(ctx, saved.ID, workspace)
		if err != nil {
			return rep, errors.New("saving repaired instance metadata failed")
		}
		rep.Changes = append(rep.Changes, "instance.json workspace_path: followed migrated agent workspace")
	}
	*inst = *saved
	keys := opts.Keys
	if keys == nil {
		keys = config.GetKeyVault()
	}
	msg, err := z.deliverKey(ctx, configPath, keys, opts.RewriteKey)
	if err != nil {
		return rep, err
	}
	if strings.Contains(msg, "already set; kept") {
		rep.Notes = append(rep.Notes, msg)
	} else {
		rep.Changes = append(rep.Changes, msg)
	}
	return rep, nil
}

func zeroClawWorkspace(inst *Instance, cfg map[string]any) string {
	agent := zeroClawAgentFor(cfg)
	if !validIDRe.MatchString(agent) {
		return inst.WorkspacePath
	}
	dir := filepath.Dir(config.ExpandHome(inst.ConfigPath))
	ws := filepath.Join(dir, "agents", agent, "workspace")
	if st, err := os.Stat(ws); err == nil && st.IsDir() {
		if _, err := os.Stat(inst.WorkspacePath); inst.WorkspacePath == "" || os.IsNotExist(err) || inst.WorkspacePath == filepath.Join(dir, "workspace") {
			return ws
		}
	}
	return inst.WorkspacePath
}

func pairedTokenCount(cfg map[string]any) int {
	toks, _ := tomlTable(cfg, "gateway")["paired_tokens"].([]any)
	return len(toks)
}

func backupInstanceFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (s *Store) FindInstance(idOrName string) (*Instance, error) {
	list, err := s.List()
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == idOrName || list[i].Name == idOrName {
			return &list[i], nil
		}
	}
	return nil, errors.New("no instance with that id or name")
}
