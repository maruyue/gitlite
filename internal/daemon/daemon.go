// Package daemon owns a mounted working copy: the FUSE server, the SQLite
// state and a Unix-socket control channel used by the CLI.
package daemon

import (
	"context"
	"crypto/sha1"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"gitlite/internal/fusefs"
	"gitlite/internal/remote"
	"gitlite/internal/state"
)

type Config struct {
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Token      string `json:"token"`
	Name       string `json:"name"`
	Email      string `json:"email"`
	Mountpoint string `json:"mountpoint"`
	StateDir   string `json:"state_dir"`
	Foreground bool   `json:"foreground"`
}

type Runtime struct {
	PID        int    `json:"pid"`
	Mountpoint string `json:"mountpoint"`
	StateDir   string `json:"state_dir"`
	Socket     string `json:"socket"`
}

type Request struct {
	Cmd     string   `json:"cmd"`
	Message string   `json:"message,omitempty"`
	Paths   []string `json:"paths,omitempty"`
	Path    string   `json:"path,omitempty"`
	Theirs  bool     `json:"theirs,omitempty"`
	Force   bool     `json:"force,omitempty"`
	Name    string   `json:"name,omitempty"`
	Email   string   `json:"email,omitempty"`
}

type Response struct {
	OK     bool   `json:"ok"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

type Daemon struct {
	cfg      Config
	store    *state.Store
	client   *remote.Client
	fsys     *fusefs.FS
	branch   string
	listener net.Listener
	socket   string
	shutdown chan struct{}
	once     sync.Once
	cmdMu    sync.Mutex
}

func stateHome() string {
	if v := os.Getenv("XDG_STATE_HOME"); v != "" {
		return v
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state")
}

func MountsDir() string { return filepath.Join(stateHome(), "gitlite", "mounts") }

func StateDirFor(mountpoint string) string {
	h := sha1.Sum([]byte(mountpoint))
	return filepath.Join(MountsDir(), hex.EncodeToString(h[:])[:16])
}

func LoadRuntime(stateDir string) (*Runtime, error) {
	b, err := os.ReadFile(filepath.Join(stateDir, "runtime.json"))
	if err != nil {
		return nil, err
	}
	var rt Runtime
	if err := json.Unmarshal(b, &rt); err != nil {
		return nil, err
	}
	return &rt, nil
}

func writeRuntime(stateDir string, rt Runtime) error {
	b, err := json.MarshalIndent(rt, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(stateDir, "runtime.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(stateDir, "runtime.json"))
}

// FindWorkingCopy locates the mount that contains path (or equals it).
func FindWorkingCopy(path string) (*Runtime, error) {
	rt, err := FindRuntime(path)
	if err != nil {
		return nil, err
	}
	if !processAlive(rt.PID) {
		return rt, fmt.Errorf("working copy at %s is not running (stale daemon); remount with `gitlite mount`", rt.Mountpoint)
	}
	return rt, nil
}

// FindRuntime is like FindWorkingCopy but tolerates a stopped daemon.
func FindRuntime(path string) (*Runtime, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	entries, _ := filepath.Glob(filepath.Join(MountsDir(), "*", "runtime.json"))
	var best *Runtime
	for _, p := range entries {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rt Runtime
		if json.Unmarshal(b, &rt) != nil || rt.Mountpoint == "" {
			continue
		}
		if abs == rt.Mountpoint || strings.HasPrefix(abs, rt.Mountpoint+string(filepath.Separator)) {
			if best == nil || len(rt.Mountpoint) > len(best.Mountpoint) {
				cp := rt
				best = &cp
			}
		}
	}
	if best == nil {
		return nil, fmt.Errorf("%s is not inside a gitlite mount", abs)
	}
	return best, nil
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// LoadMetaConfig reads mount configuration from a state database without
// needing the daemon to be alive.
func LoadMetaConfig(stateDir string) (map[string]string, error) {
	st, err := state.Open(stateDir, nil)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	out := map[string]string{}
	for _, k := range []string{"repo", "branch", "token", "name", "email", "mount"} {
		v, err := st.Meta(k)
		if err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func Call(rt *Runtime, req Request) (Response, error) {
	conn, err := net.DialTimeout("unix", rt.Socket, 3*time.Second)
	if err != nil {
		return Response{}, fmt.Errorf("daemon not reachable: %w", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{}, err
	}
	var resp Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		return Response{}, err
	}
	return resp, nil
}

// Mount starts a daemon, either in this process (--foreground) or detached.
func Mount(cfg Config) error {
	abs, err := filepath.Abs(cfg.Mountpoint)
	if err != nil {
		return err
	}
	cfg.Mountpoint = abs
	if cfg.StateDir == "" {
		cfg.StateDir = StateDirFor(abs)
	}
	if cfg.Branch == "" {
		cfg.Branch = "main"
	}
	if err := os.MkdirAll(cfg.StateDir, 0700); err != nil {
		return err
	}
	if cfg.Foreground || os.Getenv("GITLITE_DAEMON") == "1" {
		return run(cfg)
	}
	if rt, err := LoadRuntime(cfg.StateDir); err == nil && processAlive(rt.PID) {
		return fmt.Errorf("already mounted on %s (pid %d)", rt.Mountpoint, rt.PID)
	}
	_ = os.Remove(filepath.Join(cfg.StateDir, "mount.error"))
	_ = os.Remove(filepath.Join(cfg.StateDir, "runtime.json"))
	cfgBytes, _ := json.MarshalIndent(cfg, "", "  ")
	cfgPath := filepath.Join(cfg.StateDir, "mount.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0600); err != nil {
		return err
	}
	logPath := filepath.Join(cfg.StateDir, "daemon.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer lf.Close()
	cmd := exec.Command(os.Args[0], "__daemon", cfg.StateDir)
	cmd.Env = append(os.Environ(), "GITLITE_DAEMON=1")
	cmd.Stdout = lf
	cmd.Stderr = lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	exitCh := make(chan error, 1)
	go func() { exitCh <- cmd.Wait() }()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exitCh:
			msg := strings.TrimSpace(readFile(filepath.Join(cfg.StateDir, "mount.error")))
			if msg == "" {
				msg = lastLines(readFile(logPath), 8)
			}
			if msg == "" {
				msg = "daemon exited before mounting"
			}
			return errors.New(msg)
		default:
		}
		if rt, err := LoadRuntime(cfg.StateDir); err == nil && processAlive(rt.PID) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for daemon; see %s", logPath)
}

func readFile(p string) string {
	b, _ := os.ReadFile(p)
	return string(b)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func run(cfg Config) (retErr error) {
	errPath := filepath.Join(cfg.StateDir, "mount.error")
	defer func() {
		if retErr != nil {
			_ = os.WriteFile(errPath, []byte(retErr.Error()+"\n"), 0600)
			log.Printf("fatal: %v", retErr)
		}
	}()
	if cfg.Repo == "" {
		return errors.New("--repo is required")
	}
	if cfg.Name == "" {
		cfg.Name = "gitlite"
	}
	if cfg.Email == "" {
		cfg.Email = "gitlite@localhost"
	}
	client := remote.New(cfg.Repo, cfg.Token)
	store, err := state.Open(cfg.StateDir, client)
	if err != nil {
		return err
	}
	defer store.Close()

	for k, v := range map[string]string{
		"repo": cfg.Repo, "branch": cfg.Branch,
		"token": cfg.Token, "name": cfg.Name, "email": cfg.Email, "mount": cfg.Mountpoint,
	} {
		if err := store.SetMeta(k, v); err != nil {
			return err
		}
	}
	if err := syncBase(context.Background(), store, client, cfg); err != nil {
		return err
	}
	if err := prepareMountpoint(cfg.Mountpoint); err != nil {
		return err
	}
	fsys, err := fusefs.Mount(cfg.Mountpoint, store)
	if err != nil {
		return fmt.Errorf("fuse mount: %w", err)
	}
	defer func() {
		if fsys != nil {
			_ = fsys.Unmount()
		}
	}()
	socket := filepath.Join(cfg.StateDir, "ctl.sock")
	if _, err := os.Stat(socket); err == nil {
		// Remove a stale socket only if no daemon answers.
		if probe(socket) != nil {
			_ = os.Remove(socket)
		}
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("control socket: %w", err)
	}
	defer os.Remove(socket)
	_ = os.Chmod(socket, 0600)

	d := &Daemon{
		cfg:      cfg,
		store:    store,
		client:   client,
		fsys:     fsys,
		branch:   cfg.Branch,
		listener: ln,
		socket:   socket,
		shutdown: make(chan struct{}),
	}
	rt := Runtime{
		PID:        os.Getpid(),
		Mountpoint: cfg.Mountpoint,
		StateDir:   cfg.StateDir,
		Socket:     socket,
	}
	if err := writeRuntime(cfg.StateDir, rt); err != nil {
		return err
	}
	defer os.Remove(filepath.Join(cfg.StateDir, "runtime.json"))
	_ = os.Remove(filepath.Join(cfg.StateDir, "mount.json"))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	fuseDone := make(chan struct{})
	go func() {
		fsys.Wait()
		close(fuseDone)
	}()
	go d.serveControl()

	log.Printf("mounted %s/%s at %s (pid %d)", cfg.Repo, cfg.Branch, cfg.Mountpoint, os.Getpid())
	select {
	case <-fuseDone:
	case <-d.shutdown:
		_ = fsys.Unmount()
		select {
		case <-fuseDone:
		case <-time.After(3 * time.Second):
		}
	case <-sig:
		_ = fsys.Unmount()
		select {
		case <-fuseDone:
		case <-time.After(3 * time.Second):
		}
	}
	_ = ln.Close()
	return nil
}

func probe(socket string) error {
	conn, err := net.DialTimeout("unix", socket, 500*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if err := json.NewEncoder(conn).Encode(Request{Cmd: "ping"}); err != nil {
		return err
	}
	var resp Response
	return json.NewDecoder(conn).Decode(&resp)
}

func syncBase(ctx context.Context, store *state.Store, client *remote.Client, cfg Config) error {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	head, err := client.Head(ctx, cfg.Branch)
	if err != nil {
		if !store.HasBase() {
			return fmt.Errorf("cannot read %s/%s: %w", cfg.Repo, cfg.Branch, err)
		}
		log.Printf("warning: remote unavailable, using cached snapshot: %v", err)
		return nil
	}
	snap := store.Snapshot()
	if snap != nil && snap.Commit == head {
		return nil
	}
	changes, _ := store.Status()
	confs, _ := store.Conflicts()
	if store.HasBase() && (len(changes) > 0 || len(confs) > 0) {
		log.Printf("warning: remote is at %s, working copy at %s; local changes kept (run `gitlite update`)", short(head), short(snap.Commit))
		return nil
	}
	if store.HasBase() && len(changes) == 0 && len(confs) == 0 {
		log.Printf("remote moved to %s; refreshing clean working copy", short(head))
	}
	cm, err := client.GetCommit(ctx, head)
	if err != nil {
		return err
	}
	tree, err := client.GetTree(ctx, cm.Tree)
	if err != nil {
		return err
	}
	if err := store.SetBase(cm, tree); err != nil {
		return err
	}
	return store.PruneClean(nil)
}

func prepareMountpoint(p string) error {
	if err := os.MkdirAll(p, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(p)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("mountpoint %s is not empty", p)
	}
	if mounted, _ := isMounted(p); mounted {
		return fmt.Errorf("%s is already a mountpoint", p)
	}
	return nil
}

func isMounted(p string) (bool, error) {
	b, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if unescapeMount(fields[1]) == p {
			return true, nil
		}
	}
	return false, nil
}

func unescapeMount(s string) string {
	repl := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return repl.Replace(s)
}

func (d *Daemon) serveControl() {
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			return
		}
		go d.handleConn(conn)
	}
}

func (d *Daemon) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Minute))
	var req Request
	if err := json.NewDecoder(conn).Decode(&req); err != nil {
		_ = json.NewEncoder(conn).Encode(Response{Error: err.Error()})
		return
	}
	resp := d.handle(req)
	_ = json.NewEncoder(conn).Encode(resp)
}

func (d *Daemon) handle(req Request) Response {
	if req.Cmd == "ping" {
		return Response{OK: true, Output: "pong"}
	}
	if req.Cmd == "shutdown" {
		d.once.Do(func() { close(d.shutdown) })
		return Response{OK: true, Output: "unmounted"}
	}
	d.cmdMu.Lock()
	defer d.cmdMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	switch req.Cmd {
	case "status":
		changes, err := d.store.Status()
		if err != nil {
			return Response{Error: err.Error()}
		}
		return Response{OK: true, Output: formatStatus(changes)}
	case "commit":
		name, email := d.authorName(), d.authorEmail()
		if req.Name != "" {
			name = req.Name
		}
		if req.Email != "" {
			email = req.Email
		}
		res, err := d.store.Commit(ctx, d.client, d.branch, req.Message, req.Paths, remote.Identity{Name: name, Email: email, Date: time.Now().UTC()})
		if err != nil {
			return Response{Error: err.Error()}
		}
		paths := append(append([]string{}, res.Files...), res.Deleted...)
		sort.Strings(paths)
		d.fsys.InvalidatePaths(paths)
		var b strings.Builder
		fmt.Fprintf(&b, "Committed %s (%d file(s))\n", short(res.SHA), len(paths))
		for _, p := range paths {
			st := res.Statuses[p]
			if st == "" {
				st = "M"
			}
			fmt.Fprintf(&b, "  %s %s\n", st, p)
		}
		return Response{OK: true, Output: b.String()}
	case "update":
		res, err := d.store.Update(ctx, d.client, d.branch, req.Force)
		if err != nil {
			return Response{Error: err.Error()}
		}
		d.fsys.InvalidatePaths(res.Files)
		var b strings.Builder
		if res.UpToDate {
			fmt.Fprintf(&b, "Already up to date at %s\n", short(res.NewCommit))
			return Response{OK: true, Output: b.String()}
		}
		fmt.Fprintf(&b, "Updated %s -> %s (%d remote file(s))\n", short(res.OldCommit), short(res.NewCommit), len(res.Files))
		for _, p := range res.Files {
			fmt.Fprintf(&b, "  %s\n", p)
		}
		if len(res.Conflicts) > 0 {
			fmt.Fprintf(&b, "%d conflict(s):\n", len(res.Conflicts))
			for _, p := range res.Conflicts {
				fmt.Fprintf(&b, "  C %s\n", p)
			}
			fmt.Fprintf(&b, "resolve with `gitlite resolve <path> --mine|--theirs`\n")
		}
		return Response{OK: true, Output: b.String()}
	case "revert":
		if len(req.Paths) == 0 {
			return Response{Error: "revert requires at least one path"}
		}
		if err := d.store.Revert(req.Paths); err != nil {
			return Response{Error: err.Error()}
		}
		d.fsys.InvalidatePaths(req.Paths)
		label := strings.Join(req.Paths, ", ")
		if len(req.Paths) == 1 && req.Paths[0] == "" {
			label = "all changes"
		}
		return Response{OK: true, Output: "reverted " + label + "\n"}
	case "diff":
		out, err := d.store.Diff(ctx, req.Paths)
		if err != nil {
			return Response{Error: err.Error()}
		}
		if out == "" {
			out = "no local changes\n"
		}
		return Response{OK: true, Output: out}
	case "conflicts":
		if req.Path != "" {
			out, err := d.store.ConflictText(req.Path)
			if errors.Is(err, sql.ErrNoRows) {
				return Response{OK: true, Output: "no conflict on " + req.Path + "\n"}
			}
			if err != nil {
				return Response{Error: err.Error()}
			}
			return Response{OK: true, Output: out}
		}
		cs, err := d.store.Conflicts()
		if err != nil {
			return Response{Error: err.Error()}
		}
		if len(cs) == 0 {
			return Response{OK: true, Output: "no conflicts\n"}
		}
		var b strings.Builder
		for _, c := range cs {
			fmt.Fprintf(&b, "C %s (%s) base=%s local=%s remote=%s\n", c.Path, c.Kind, verShort(c.Base), verShort(c.Local), verShort(c.Remote))
		}
		return Response{OK: true, Output: b.String()}
	case "resolve":
		if req.Path == "" {
			return Response{Error: "resolve requires a path"}
		}
		if err := d.store.ResolveConflict(req.Path, req.Theirs); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return Response{Error: "no conflict on " + req.Path}
			}
			return Response{Error: err.Error()}
		}
		d.fsys.InvalidatePaths([]string{req.Path})
		side := "mine"
		if req.Theirs {
			side = "theirs"
		}
		return Response{OK: true, Output: fmt.Sprintf("resolved %s (%s)\n", req.Path, side)}
	case "info":
		return Response{OK: true, Output: d.info()}
	default:
		return Response{Error: "unknown command: " + req.Cmd}
	}
}

func (d *Daemon) authorName() string {
	v, _ := d.store.Meta("name")
	if v == "" {
		return "gitlite"
	}
	return v
}

func (d *Daemon) authorEmail() string {
	v, _ := d.store.Meta("email")
	if v == "" {
		return "gitlite@localhost"
	}
	return v
}

func (d *Daemon) info() string {
	snap := d.store.Snapshot()
	changes, _ := d.store.Status()
	confs, _ := d.store.Conflicts()
	size, n := d.store.Cache().DiskSize()
	var b strings.Builder
	fmt.Fprintf(&b, "Repository: %s\n", d.cfg.Repo)
	fmt.Fprintf(&b, "Branch:     %s\n", d.branch)
	fmt.Fprintf(&b, "Remote:     %s\n", remote.GitHubAPI)
	if snap != nil {
		fmt.Fprintf(&b, "Commit:     %s\n", short(snap.Commit))
		fmt.Fprintf(&b, "Date:       %s\n", snap.Time.Format(time.RFC3339))
		fmt.Fprintf(&b, "Message:    %s\n", oneLine(snap.Message))
		fmt.Fprintf(&b, "Files:      %d (%d bytes)\n", len(snap.Entries), snap.TotalSize)
	}
	fmt.Fprintf(&b, "Mount:      %s\n", d.cfg.Mountpoint)
	fmt.Fprintf(&b, "State:      %s\n", d.cfg.StateDir)
	fmt.Fprintf(&b, "Cache:      %d bytes in %d blob(s)\n", size, n)
	fmt.Fprintf(&b, "Local:      %s\n", changeSummary(changes))
	fmt.Fprintf(&b, "Conflicts:  %d\n", len(confs))
	return b.String()
}

func formatStatus(changes []state.Change) string {
	if len(changes) == 0 {
		return "working copy is clean\n"
	}
	var b strings.Builder
	for _, ch := range changes {
		letter := ch.Status
		if ch.Conflict {
			letter = "C"
		}
		fmt.Fprintf(&b, "%s       %s\n", letter, ch.Path)
	}
	fmt.Fprintf(&b, "\n%s\n", changeSummary(changes))
	return b.String()
}

func changeSummary(changes []state.Change) string {
	var a, m, del, c int
	for _, ch := range changes {
		if ch.Conflict {
			c++
			continue
		}
		switch ch.Status {
		case "A":
			a++
		case "M":
			m++
		case "D":
			del++
		}
	}
	return fmt.Sprintf("%d added, %d modified, %d deleted, %d conflicted", a, m, del, c)
}

func verShort(v state.FileVersion) string {
	if !v.Exists {
		return "deleted"
	}
	return short(v.SHA)
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 80 {
		return s[:77] + "..."
	}
	return s
}

// Unmount stops the daemon for a working copy.
func Unmount(mountpoint string) error {
	rt, err := FindWorkingCopy(mountpoint)
	if err != nil && rt == nil {
		return err
	}
	if rt == nil {
		return err
	}
	resp, callErr := Call(rt, Request{Cmd: "shutdown"})
	if callErr == nil && resp.OK {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(rt.StateDir, "runtime.json")); os.IsNotExist(err) {
				return nil
			}
			time.Sleep(50 * time.Millisecond)
		}
		return nil
	}
	// Fallback: ask the kernel helper to unmount, then clean runtime.
	cmd := exec.Command("fusermount3", "-u", rt.Mountpoint)
	if out, ferr := cmd.CombinedOutput(); ferr != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = ferr.Error()
		}
		return fmt.Errorf("unmount failed: %s", msg)
	}
	_ = os.Remove(filepath.Join(rt.StateDir, "runtime.json"))
	_ = os.Remove(filepath.Join(rt.StateDir, "ctl.sock"))
	return nil
}
