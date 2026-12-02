package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gitlite/internal/daemon"
	"gitlite/internal/remote"
)

const version = "0.2.0"

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "__daemon" {
		if err := runHiddenDaemon(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, "gitlite:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "mount":
		err = cmdMount(os.Args[2:])
	case "unmount", "umount":
		err = cmdUnmount(os.Args[2:])
	case "status", "st":
		err = cmdDaemonSimple("status", os.Args[2:])
	case "commit", "ci":
		err = cmdCommit(os.Args[2:])
	case "update", "up":
		err = cmdUpdate(os.Args[2:])
	case "info":
		err = cmdDaemonSimple("info", os.Args[2:])
	case "diff", "di":
		err = cmdDiff(os.Args[2:])
	case "revert":
		err = cmdRevert(os.Args[2:])
	case "conflicts":
		err = cmdConflicts(os.Args[2:])
	case "resolve":
		err = cmdResolve(os.Args[2:])
	case "config":
		err = cmdConfig(os.Args[2:])
	case "log":
		err = cmdLog(os.Args[2:])
	case "list", "ls":
		err = cmdList(os.Args[2:])
	case "cat":
		err = cmdCat(os.Args[2:])
	case "version", "-v", "--version":
		fmt.Printf("gitlite %s\n", version)
	case "help", "-h", "--help":
		usage()
	default:
		err = fmt.Errorf("unknown command %q (run `gitlite help`)", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "gitlite:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`gitlite - a GitHub client with an SVN-style lazy FUSE working copy

Working copy:
  gitlite mount   --repo owner/name --dir MOUNT [--branch main] [--token T]
                 [--name NAME --email EMAIL] [--foreground]
  gitlite unmount [MOUNT] [-d MOUNT]
  gitlite status  [MOUNT] [-d MOUNT]
  gitlite commit  -m MESSAGE [MOUNT|PATHS...] [-d MOUNT]
  gitlite update  [MOUNT] [-d MOUNT] [--force]
  gitlite diff    [MOUNT|PATHS...] [-d MOUNT]
  gitlite revert  [MOUNT|PATHS...] [-d MOUNT]
  gitlite conflicts [MOUNT|PATH] [-d MOUNT]
  gitlite resolve PATH (--mine|--theirs) [-d MOUNT]
  gitlite info    [MOUNT] [-d MOUNT]

Inside a mount, -d/--repo are inferred automatically.
Server-side GitHub history (does not read a local repository):
  gitlite log     [-n N] [-v] [-d MOUNT] [--repo owner/name]
  gitlite list    [PATH] [--rev SHA|HEAD] [-d MOUNT] [--repo owner/name]
  gitlite cat     PATH[@REV] [-d MOUNT] [--repo owner/name]

Config (one-time default for commands run outside a mount):
  gitlite config set --repo owner/name [--branch main] [--token T]
  gitlite config show | path
  file: ~/.config/gitlite/config.json

GitHub API: https://api.github.com (fixed)
`)
}

// ---------------------------------------------------------------- config

type fileConfig struct {
	Repo   string `json:"repo"`
	Branch string `json:"branch"`
	Token  string `json:"token"`
	Name   string `json:"name"`
	Email  string `json:"email"`
}

func configPath() string {
	if v := os.Getenv("XDG_CONFIG_HOME"); v != "" {
		return filepath.Join(v, "gitlite", "config.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "gitlite", "config.json")
}

func loadFileConfig() (fileConfig, error) {
	var c fileConfig
	b, err := os.ReadFile(configPath())
	if err != nil {
		if os.IsNotExist(err) {
			return c, nil
		}
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("parse %s: %w", configPath(), err)
	}
	return c, nil
}

type remoteConfig struct {
	Repo   string
	Branch string
	Token  string
	Name   string
	Email  string
}

func cmdConfig(args []string) error {
	if len(args) == 0 {
		return configShow()
	}
	switch args[0] {
	case "path":
		fmt.Println(configPath())
		return nil
	case "show":
		return configShow()
	case "set":
		fs := flag.NewFlagSet("config set", flag.ContinueOnError)
		repo := fs.String("repo", "", "owner/name")
		branch := fs.String("branch", "", "branch")
		token := fs.String("token", "", "access token")
		name := fs.String("name", "", "commit author name")
		email := fs.String("email", "", "commit author email")
		if err := parseArgs(fs, args[1:]); err != nil {
			return err
		}
		c, err := loadFileConfig()
		if err != nil {
			return err
		}
		if *repo != "" {
			if !strings.Contains(*repo, "/") {
				return errors.New("--repo must be owner/name")
			}
			c.Repo = *repo
		}
		if *branch != "" {
			c.Branch = *branch
		}
		if *token != "" {
			c.Token = *token
		}
		if *name != "" {
			c.Name = *name
		}
		if *email != "" {
			c.Email = *email
		}
		if err := writeFileConfig(c); err != nil {
			return err
		}
		fmt.Printf("wrote %s\n", configPath())
		return nil
	default:
		return fmt.Errorf("unknown config command %q (use set, show or path)", args[0])
	}
}

func configShow() error {
	c, err := loadFileConfig()
	if err != nil {
		return err
	}
	if c.Token != "" {
		c.Token = "***"
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	fmt.Printf("path: %s\n%s\n", configPath(), b)
	return nil
}

func writeFileConfig(c fileConfig) error {
	path := configPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

type remoteFlagValues struct {
	dir    *string
	repo   *string
	branch *string
	token  *string
}

func addRemoteFlags(fs *flag.FlagSet) *remoteFlagValues {
	return &remoteFlagValues{
		dir:    fs.String("d", "", "working copy (optional)"),
		repo:   fs.String("repo", "", "owner/name"),
		branch: fs.String("branch", "", "branch"),
		token:  fs.String("token", "", "access token"),
	}
}

func (v *remoteFlagValues) resolve() (remoteConfig, error) {
	return resolveRemote(workcopyDir(*v.dir), *v.repo, *v.branch, *v.token)
}

func resolveRemote(dir, repo, branch, token string) (remoteConfig, error) {
	cfg, err := loadFileConfig()
	if err != nil {
		return remoteConfig{}, err
	}
	out := remoteConfig{}

	// Working-copy context (cwd or -d) is more specific than the config file.
	if dir != "" {
		if rt, err := daemon.FindRuntime(dir); err == nil {
			if meta, err := daemon.LoadMetaConfig(rt.StateDir); err == nil {
				out.Repo = meta["repo"]
				out.Branch = meta["branch"]
				out.Token = meta["token"]
				out.Name = meta["name"]
				out.Email = meta["email"]
			}
		}
	}
	fill := func(dst *string, v string) {
		if *dst == "" {
			*dst = v
		}
	}
	fill(&out.Repo, cfg.Repo)
	fill(&out.Branch, cfg.Branch)
	fill(&out.Token, cfg.Token)
	fill(&out.Name, cfg.Name)
	fill(&out.Email, cfg.Email)

	// Explicit flags win over everything.
	if repo != "" {
		out.Repo = repo
	}
	if branch != "" {
		out.Branch = branch
	}
	// A token in the environment overrides a mounted/config token, but an
	// explicit --token still wins.
	if token != "" {
		out.Token = token
	} else if v := os.Getenv("GITLITE_TOKEN"); v != "" {
		out.Token = v
	} else if v := os.Getenv("GITHUB_TOKEN"); v != "" {
		out.Token = v
	}

	if out.Branch == "" {
		out.Branch = "main"
	}
	if out.Name == "" || out.Email == "" {
		n, e := defaultIdentity()
		if out.Name == "" {
			out.Name = n
		}
		if out.Email == "" {
			out.Email = e
		}
	}
	if out.Repo == "" {
		return out, errors.New("no repository selected: run inside a gitlite mount, pass --repo owner/name, or run `gitlite config set --repo owner/name`")
	}
	if !strings.Contains(out.Repo, "/") {
		return out, errors.New("--repo must be owner/name")
	}
	return out, nil
}

func workcopyDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// workdirFor resolves a working copy from -d, a positional mount/file path,
// or the current directory. Positional arguments are still used as filters.
func workdirFor(flagDir string, args []string) (string, error) {
	if flagDir != "" {
		return flagDir, nil
	}
	for _, a := range args {
		if a == "" || strings.HasPrefix(a, "-") {
			continue
		}
		if rt, err := daemon.FindWorkingCopy(a); err == nil {
			return rt.Mountpoint, nil
		}
	}
	if rt, err := daemon.FindWorkingCopy("."); err == nil {
		return rt.Mountpoint, nil
	}
	_, err := daemon.FindWorkingCopy(".")
	return "", err
}

func defaultIdentity() (string, string) {
	name := "gitlite"
	if u, err := user.Current(); err == nil && u.Username != "" {
		name = u.Username
	}
	host, _ := os.Hostname()
	if host == "" {
		host = "localhost"
	}
	return name, name + "@" + host
}

func clientFor(c remoteConfig) *remote.Client {
	return remote.New(c.Repo, c.Token)
}

// ---------------------------------------------------------------- mount

func cmdMount(args []string) error {
	fs := flag.NewFlagSet("mount", flag.ContinueOnError)
	repo := fs.String("repo", "", "owner/name")
	dir := fs.String("dir", "", "mountpoint")
	branch := fs.String("branch", "", "branch")
	token := fs.String("token", "", "access token")
	name := fs.String("name", "", "commit author name")
	email := fs.String("email", "", "commit author email")
	foreground := fs.Bool("foreground", false, "stay in the foreground")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if *dir == "" {
		return errors.New("mount requires --dir MOUNTPOINT")
	}
	c, err := resolveRemote(*dir, *repo, *branch, *token)
	if err != nil {
		return err
	}
	if *name != "" {
		c.Name = *name
	}
	if *email != "" {
		c.Email = *email
	}
	cfg := daemon.Config{
		Repo:       c.Repo,
		Branch:     c.Branch,
		Token:      c.Token,
		Name:       c.Name,
		Email:      c.Email,
		Mountpoint: *dir,
		Foreground: *foreground,
	}
	if err := daemon.Mount(cfg); err != nil {
		return err
	}
	if !*foreground {
		abs, _ := filepath.Abs(*dir)
		fmt.Printf("mounted %s@%s at %s\n", c.Repo, c.Branch, abs)
		fmt.Printf("state: %s\n", daemon.StateDirFor(abs))
		fmt.Println("try: ls; gitlite status; gitlite commit -m msg")
	}
	return nil
}

func cmdUnmount(args []string) error {
	fs := flag.NewFlagSet("unmount", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	target := *dir
	if target == "" && fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	if target == "" {
		target = "."
	}
	if err := daemon.Unmount(target); err != nil {
		return err
	}
	fmt.Println("unmounted")
	return nil
}

func workcopyContext(flagDir string, args []string) (string, []string, error) {
	wd, err := workdirFor(flagDir, args)
	if err != nil {
		return "", nil, err
	}
	rt, err := mustRuntime(wd)
	if err != nil {
		return "", nil, err
	}
	paths, err := repoPaths(rt, args)
	if err != nil {
		return "", nil, err
	}
	return wd, paths, nil
}

func mustRuntime(dir string) (*daemon.Runtime, error) {
	if dir == "" {
		dir = "."
	}
	rt, err := daemon.FindWorkingCopy(dir)
	if err != nil {
		return nil, err
	}
	return rt, nil
}

func runDaemonCommand(dir string, req daemon.Request) (string, error) {
	rt, err := mustRuntime(dir)
	if err != nil {
		return "", err
	}
	resp, err := daemon.Call(rt, req)
	if err != nil {
		return "", err
	}
	if !resp.OK {
		return "", errors.New(resp.Error)
	}
	return resp.Output, nil
}

func runDaemonAction(flagDir string, args []string, req daemon.Request) error {
	wd, err := workdirFor(flagDir, args)
	if err != nil {
		return err
	}
	out, err := runDaemonCommand(wd, req)
	if err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}

func runWorkcopy(flagDir string, args []string, makeReq func([]string) daemon.Request) error {
	wd, paths, err := workcopyContext(flagDir, args)
	if err != nil {
		return err
	}
	out, err := runDaemonCommand(wd, makeReq(paths))
	if err != nil {
		return err
	}
	fmt.Print(out)
	return nil
}

func cmdDaemonSimple(cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return runDaemonAction(*dir, fs.Args(), daemon.Request{Cmd: cmd})
}

func cmdCommit(args []string) error {
	fs := flag.NewFlagSet("commit", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	msg := fs.String("m", "", "commit message")
	name := fs.String("name", "", "author name")
	email := fs.String("email", "", "author email")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if strings.TrimSpace(*msg) == "" {
		return errors.New("commit requires -m MESSAGE")
	}
	return runWorkcopy(*dir, fs.Args(), func(paths []string) daemon.Request {
		return daemon.Request{Cmd: "commit", Message: *msg, Paths: paths, Name: *name, Email: *email}
	})
}

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	force := fs.Bool("force", false, "keep local changes on conflicts")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return runDaemonAction(*dir, fs.Args(), daemon.Request{Cmd: "update", Force: *force})
}

func cmdDiff(args []string) error {
	fs := flag.NewFlagSet("diff", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return runWorkcopy(*dir, fs.Args(), func(paths []string) daemon.Request {
		return daemon.Request{Cmd: "diff", Paths: paths}
	})
}

func cmdRevert(args []string) error {
	fs := flag.NewFlagSet("revert", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return runWorkcopy(*dir, fs.Args(), func(paths []string) daemon.Request {
		if len(paths) == 0 {
			paths = []string{""}
		}
		return daemon.Request{Cmd: "revert", Paths: paths}
	})
}

func cmdConflicts(args []string) error {
	fs := flag.NewFlagSet("conflicts", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	return runWorkcopy(*dir, fs.Args(), func(paths []string) daemon.Request {
		path := ""
		if len(paths) > 0 {
			path = paths[0]
		}
		return daemon.Request{Cmd: "conflicts", Path: path}
	})
}

func cmdResolve(args []string) error {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	dir := fs.String("d", "", "mountpoint or a path inside it")
	mine := fs.Bool("mine", false, "keep the local version")
	theirs := fs.Bool("theirs", false, "take the server version")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if *mine == *theirs {
		return errors.New("resolve requires exactly one of --mine or --theirs")
	}
	if fs.NArg() != 1 {
		return errors.New("resolve requires exactly one PATH")
	}
	return runWorkcopy(*dir, fs.Args(), func(paths []string) daemon.Request {
		return daemon.Request{Cmd: "resolve", Path: paths[0], Theirs: *theirs}
	})
}

func parseArgs(fs *flag.FlagSet, args []string) error {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' && a != "-" {
			name := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			f := fs.Lookup(name)
			flags = append(flags, a)
			if f != nil && !isBoolFlag(f) && !strings.Contains(a, "=") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		pos = append(pos, a)
	}
	return fs.Parse(append(flags, pos...))
}

func isBoolFlag(f *flag.Flag) bool {
	type boolFlag interface{ IsBoolFlag() bool }
	if bf, ok := f.Value.(boolFlag); ok {
		return bf.IsBoolFlag()
	}
	return false
}

func repoPaths(rt *daemon.Runtime, args []string) ([]string, error) {
	if len(args) == 0 {
		return nil, nil
	}
	mnt := filepath.Clean(rt.Mountpoint)
	cwd, _ := os.Getwd()
	cwdAbs, _ := filepath.Abs(cwd)
	cwdAbs = filepath.Clean(cwdAbs)
	cwdInside := cwdAbs == mnt || strings.HasPrefix(cwdAbs, mnt+string(filepath.Separator))
	var out []string
	seen := map[string]bool{}
	for _, a := range args {
		var abs string
		if filepath.IsAbs(a) {
			abs = filepath.Clean(a)
		} else if cwdInside {
			abs, _ = filepath.Abs(a)
			abs = filepath.Clean(abs)
		} else {
			abs = filepath.Clean(filepath.Join(mnt, a))
		}
		var rel string
		switch {
		case abs == mnt:
			rel = ""
		case strings.HasPrefix(abs, mnt+string(filepath.Separator)):
			rel = filepath.ToSlash(strings.TrimPrefix(abs, mnt+string(filepath.Separator)))
		default:
			return nil, fmt.Errorf("%s is outside the working copy %s", a, mnt)
		}
		if !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out, nil
}

// ---------------------------------------------------------------- GitHub reads

func cmdLog(args []string) error {
	fs := flag.NewFlagSet("log", flag.ContinueOnError)
	rf := addRemoteFlags(fs)
	limit := fs.Int("n", 20, "number of revisions")
	verbose := fs.Bool("v", false, "show changed paths")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	c, err := rf.resolve()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := clientFor(c)
	logs, err := client.Log(ctx, c.Branch, *limit)
	if err != nil {
		return err
	}
	if len(logs) == 0 {
		fmt.Println("no revisions")
		return nil
	}
	for _, cm := range logs {
		fmt.Printf("%-8s %s  %-28s %s\n", shortSHA(cm.SHA), cm.Author.Date.Local().Format("2006-01-02 15:04:05"), authorString(cm), firstLine(cm.Message))
		if *verbose {
			files, err := client.CommitFiles(ctx, cm.SHA)
			if err != nil {
				return err
			}
			for _, f := range files {
				fmt.Printf("    %-10s %s\n", f.Status, f.Filename)
			}
		}
	}
	return nil
}

func cmdList(args []string) error {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	rf := addRemoteFlags(fs)
	rev := fs.String("rev", "", "revision (SHA or HEAD)")
	recursive := fs.Bool("R", false, "recursive")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	c, err := rf.resolve()
	if err != nil {
		return err
	}
	spec := *rev
	if spec == "" {
		spec = "HEAD"
	}
	prefix := ""
	if fs.NArg() > 0 {
		prefix = strings.Trim(fs.Arg(0), "/")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := clientFor(c)
	sha, err := client.ResolveRevision(ctx, c.Branch, spec)
	if err != nil {
		return err
	}
	cm, err := client.GetCommit(ctx, sha)
	if err != nil {
		return err
	}
	tree, err := client.GetTree(ctx, cm.Tree)
	if err != nil {
		return err
	}
	var entries []remote.TreeEntry
	for _, e := range tree {
		if prefix != "" && e.Path != prefix && !strings.HasPrefix(e.Path, prefix+"/") {
			continue
		}
		rel := e.Path
		if prefix != "" {
			rel = strings.TrimPrefix(strings.TrimPrefix(e.Path, prefix), "/")
		}
		if rel == "" {
			continue
		}
		if !*recursive && strings.Contains(rel, "/") {
			continue
		}
		entries = append(entries, remote.TreeEntry{Path: rel, Mode: e.Mode, Type: e.Type, Size: e.Size})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	for _, e := range entries {
		if e.Type == "tree" {
			fmt.Printf("d %-6s            %s/\n", e.Mode, e.Path)
		} else {
			fmt.Printf("f %-6s %10d  %s\n", e.Mode, e.Size, e.Path)
		}
	}
	return nil
}

func cmdCat(args []string) error {
	fs := flag.NewFlagSet("cat", flag.ContinueOnError)
	rf := addRemoteFlags(fs)
	rev := fs.String("rev", "", "revision (SHA or HEAD)")
	if err := parseArgs(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("cat requires exactly one PATH[@REV]")
	}
	arg := fs.Arg(0)
	spec := *rev
	if i := strings.LastIndex(arg, "@"); i > 0 {
		spec = arg[i+1:]
		arg = arg[:i]
	}
	if spec == "" {
		spec = "HEAD"
	}
	path := strings.Trim(arg, "/")
	c, err := rf.resolve()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	client := clientFor(c)
	sha, err := client.ResolveRevision(ctx, c.Branch, spec)
	if err != nil {
		return err
	}
	cm, err := client.GetCommit(ctx, sha)
	if err != nil {
		return err
	}
	tree, err := client.GetTree(ctx, cm.Tree)
	if err != nil {
		return err
	}
	for _, e := range tree {
		if e.Path != path {
			continue
		}
		if e.Type == "tree" {
			return fmt.Errorf("%s is a directory", path)
		}
		data, err := client.GetBlob(ctx, e.SHA)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(data)
		return err
	}
	return fmt.Errorf("%s not found at %s", path, shortSHA(sha))
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

func authorString(cm remote.Commit) string {
	if cm.Author.Name == "" {
		return cm.Author.Email
	}
	return cm.Author.Name
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if s == "" {
		return "(no message)"
	}
	return s
}

func runHiddenDaemon(args []string) error {
	if len(args) != 1 {
		return errors.New("__daemon requires a state directory")
	}
	stateDir := args[0]
	b, err := os.ReadFile(filepath.Join(stateDir, "mount.json"))
	if err != nil {
		return err
	}
	var cfg daemon.Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return err
	}
	cfg.StateDir = stateDir
	cfg.Foreground = true
	return daemon.Mount(cfg)
}
