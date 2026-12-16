// Package config loads homebase.json: the list of apps to supervise.
package config

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

type Config struct {
	// Listen is the dashboard's address, e.g. "0.0.0.0:8090". Keep it behind
	// a firewall rule that only allows Tailscale (the install scripts add one).
	Listen string `json:"listen"`
	// LogDir holds one rolling log file per app. Relative paths are resolved
	// against the config file's folder.
	LogDir string `json:"log_dir"`
	Alerts Alerts `json:"alerts"`
	// AI, when present, lets the dashboard (and Loom on another machine)
	// chat with models served by Ollama on this PC. See internal/ai.
	AI *AI `json:"ai,omitempty"`
	// Projects, when present, adds a read-only Projects page: the git repos
	// in these folders, what changed in them, and their files. See internal/projects.
	Projects *Projects `json:"projects,omitempty"`
	// Away, when present, works through a queue of coding tasks while you're
	// away from this PC: the local model on a branch, Claude Code reviewing
	// (and fixing) it. Needs Projects. See internal/away.
	Away *Away `json:"away,omitempty"`
	// Backups, when present, saves each app's "backup" paths every night. See internal/backup.
	Backups *Backups `json:"backups,omitempty"`
	// Updates, when present, checks apps' repos for new commits and puts an
	// Update button on the dashboard. See internal/deploy.
	Updates *Updates `json:"updates,omitempty"`
	// Peers, when present, are other machines running homebase that this one
	// watches and can send backups to. See internal/peers.
	Peers *Peers `json:"peers,omitempty"`
	// Monitor, when present, watches disk space and temperature. See internal/resources.
	Monitor *Monitor `json:"monitor,omitempty"`
	Apps    []App    `json:"apps"`
}

// Backups says when and where. What to save is each app's own "backup" list.
type Backups struct {
	// Dir holds the backups, one folder per app. Default "backups", next to
	// the config. It must not be inside anything that's backed up.
	Dir string `json:"dir"`
	// At is when, in this machine's time. Default "03:30".
	At string `json:"at"`
	// KeepDays: older backups are deleted, but never an app's newest. Default 14.
	KeepDays int `json:"keep_days"`
	// CopyTo are folders that get a second copy, e.g. on another drive.
	CopyTo []string `json:"copy_to,omitempty"`
	// CopyToPeers are names from peers.machines that get a second copy. They
	// need accept_backups in their own config.
	CopyToPeers []string `json:"copy_to_peers,omitempty"`
	// AcceptBackups lets peers (with the shared token) leave their copies
	// here, in Dir/from-<machine>.
	AcceptBackups bool `json:"accept_backups,omitempty"`
}

// Updates checks each app's "source" repo for commits it isn't running yet.
type Updates struct {
	CheckEveryMin int `json:"check_every_min"` // default 30
}

func (u Updates) CheckEvery() time.Duration { return time.Duration(u.CheckEveryMin) * time.Minute }

// Peers are the other machines running homebase.
type Peers struct {
	// EnvFile holds PEER_TOKEN, the same on every machine: it's what lets one
	// leave backups on another. Only needed for that.
	EnvFile string `json:"env_file,omitempty"`
	// Me is this machine's own name, as the others know it. Default: its
	// hostname, which on a laptop can change from network to network.
	Me       string `json:"me,omitempty"`
	Machines []Peer `json:"machines"`
}

// StandIn lets another machine run an app while this one is away, from the
// latest copy of its data, and hand the data back afterwards. The app's home
// names who may (By); the machine standing in says for whom (For). Both list
// the app's data, in the same order. See internal/standin.
type StandIn struct {
	By  string `json:"by,omitempty"`  // at home: the one machine that may stand in
	For string `json:"for,omitempty"` // on the stand-in: the app's home, from peers.machines
	// Data is what the app writes: files or folders, relative to its dir.
	// Only this is copied, so leave out secrets and anything rebuilt.
	Data []string `json:"data"`
	// AfterMin: on the stand-in, how long its home must be gone first.
	// Default 10, at least 3 (see Home.Prepare).
	AfterMin int `json:"after_min,omitempty"`
}

type Peer struct {
	Name string `json:"name"` // lowercase letters, digits and dashes
	URL  string `json:"url"`  // its dashboard, e.g. http://mini:8090/
	// AlertAfterMin sends a notification once it hasn't answered for this
	// long. 0 only shows it on the dashboard: for a PC that's often off.
	AlertAfterMin int `json:"alert_after_min"`
}

// Monitor adds disk space and temperature to the dashboard, with alerts.
type Monitor struct {
	// Disks: folders whose disks to watch besides the ones homebase and its
	// backups are on.
	Disks            []string `json:"disks,omitempty"`
	DiskAlertPercent int      `json:"disk_alert_percent"` // default 90
	TempAlertC       int      `json:"temp_alert_c"`       // processor, for 5 minutes; default 90
}

// Away configures the task queue (internal/away). Paths are on this PC.
type Away struct {
	// Runner is a Loom checkout: its tools/qwen runs the local model with
	// Loom's own agent loop (npx vitest; needs node_modules there).
	Runner string `json:"runner"`
	// Worktrees is where each task gets its own git worktree while it runs.
	Worktrees string `json:"worktrees"`
	// Claude is the Claude Code CLI (logged in on this PC). Default "claude".
	Claude string `json:"claude"`
	// Ollama and Model for the local model. Defaults: ai.ollama and
	// "qwen3-coder:30b".
	Ollama string `json:"ollama"`
	Model  string `json:"model"`
	// IdleMinutes: in "when idle" mode, start after this long without
	// keyboard or mouse input (needs `homebase -idle-report` running in your
	// session). Default 20.
	IdleMinutes int `json:"idle_minutes"`
	// Rounds the local model gets (Claude sending it back with notes)
	// before Claude fixes the branch itself. Default 2.
	Rounds int `json:"rounds"`
	// Push lists projects whose finished away/… branches are pushed to their
	// origin (a private clone you review on GitHub). Others are never pushed.
	Push []string `json:"push,omitempty"`
	// Path: folders put in front of PATH for the local model's checks and
	// Claude Code (e.g. Python's user Scripts folder, where pip put ruff).
	Path []string `json:"path,omitempty"`
	// Tests: a project's test command for the local model's run_tests tool,
	// by project id, e.g. {"Parliament-Dev": "python manage.py test src"}.
	// Without one Loom's runner picks one itself (npm test, pytest…) or none.
	Tests map[string]string `json:"tests,omitempty"`
	// EmbedModel finds similar past tasks to show the local model (Ollama).
	// Default "nomic-embed-text"; "off" shows none.
	EmbedModel string `json:"embed_model,omitempty"`
	// RecallHoldout: every Nth task runs without earlier examples on purpose,
	// so the Track record can compare fairly. Default 3; -1 never.
	RecallHoldout int `json:"recall_holdout,omitempty"`
	// Autofill: projects Away may queue work for itself when its queue is
	// empty (Claude writes and proves a tests task, or Away plants a bug for
	// a drill), and how many a day, e.g. {"Parliament-Dev": 10}. Python test
	// commands only.
	Autofill map[string]int `json:"autofill,omitempty"`
}

// Projects lists the folders whose git repos the Projects page shows.
type Projects struct {
	Roots []string `json:"roots"`
	// RemoteEdit lets Loom on another machine open and edit these projects
	// (internal/projects/remote.go), with the token in remote-token.txt
	// next to homebase.json.
	RemoteEdit bool `json:"remote_edit,omitempty"`
}

// AI points homebase at an Ollama server. Ollama itself stays on 127.0.0.1;
// homebase is the one door to it, behind the same Tailscale-only firewall
// rule and CSRF checks as the rest of the dashboard.
type AI struct {
	// Ollama is the server's address. Default http://127.0.0.1:11434.
	Ollama string `json:"ollama"`
	// DefaultModel is picked first in the chat page, e.g. "qwen3-coder:30b".
	DefaultModel string `json:"default_model"`
}

// Alerts sends phone notifications through ntfy (https://ntfy.sh).
//
// The ntfy topic URL works like a password (anyone with it can read your
// alerts), and this config is committed to git, so keep the URL out of it:
// put NTFY_URL=... in EnvFile, or set HOMEBASE_NTFY_URL.
type Alerts struct {
	NtfyURL string `json:"ntfy_url"`
	EnvFile string `json:"env_file"`
	// DashboardURL opens when you tap a notification.
	DashboardURL string `json:"dashboard_url"`
	// A crash loop is CrashLoopRestarts restarts within CrashLoopWindowMin minutes.
	CrashLoopRestarts  int `json:"crash_loop_restarts"`
	CrashLoopWindowMin int `json:"crash_loop_window_min"`
	// StartupSummary sends "homebase is up: 2/2 running" shortly after boot.
	StartupSummary bool `json:"startup_summary"`
}

func (a Alerts) CrashLoopWindow() time.Duration {
	return time.Duration(a.CrashLoopWindowMin) * time.Minute
}

// ResolveNtfyURL finds the topic URL: HOMEBASE_NTFY_URL wins, then NTFY_URL
// from EnvFile, then NtfyURL. "" means alerts are off.
func (a Alerts) ResolveNtfyURL() (string, error) {
	raw := a.NtfyURL
	if a.EnvFile != "" {
		env, err := ReadEnvFile(a.EnvFile)
		if err != nil {
			return "", fmt.Errorf("alerts env file: %w", err)
		}
		if v := env["NTFY_URL"]; v != "" {
			raw = v
		}
	}
	if v := os.Getenv("HOMEBASE_NTFY_URL"); v != "" {
		raw = v
	}
	if raw == "" {
		return "", nil
	}
	// Don't include the value in the error: it's a secret.
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || len(u.Path) < 2 {
		return "", fmt.Errorf("the ntfy URL must look like https://ntfy.sh/<topic>")
	}
	// Plain http only for an ntfy server on this same machine.
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && !(u.Scheme == "http" && local) {
		return "", fmt.Errorf("the ntfy URL must use https (http is only allowed for localhost)")
	}
	return raw, nil
}

type App struct {
	// Name is the app's ID in URLs and log files: lowercase letters, digits, dashes.
	Name  string `json:"name"`
	Title string `json:"title"`

	// What to run. Command may be a path relative to Dir. ${HOME} and other
	// ${VAR}s are expanded here, in Env, EnvFile and Source (see expandApp).
	Dir     string   `json:"dir"`
	Command string   `json:"command"`
	Args    []string `json:"args"`

	// Env adds variables to the app's environment. EnvFile is a KEY=VALUE file
	// read at start time: put secrets there, outside any git repo.
	Env     map[string]string `json:"env"`
	EnvFile string            `json:"env_file"`

	// URL is where the dashboard links to (e.g. the Tailscale name).
	// Health is polled to decide up/down; usually the same app on 127.0.0.1.
	URL    string `json:"url"`
	Health string `json:"health"`

	// LogFile is a log another program writes for this app, shown in its
	// Logs panel: for apps that usually run outside homebase (Ollama's tray
	// app logs to ${LOCALAPPDATA}\Ollama\server.log). ${VAR}s are expanded.
	LogFile string `json:"log_file,omitempty"`
	// LogSkip leaves matching lines of LogFile out of the Logs panel: Go
	// regular expressions, e.g. the requests homebase itself makes to check on
	// the app, which would otherwise drown out everything else.
	LogSkip []string `json:"log_skip,omitempty"`
	// ExternalOK: running outside homebase is this app's normal state (Ollama
	// runs from its tray app), so show that as healthy rather than as a
	// duplicate to clean up. Homebase still starts it when it isn't running.
	ExternalOK bool `json:"external_ok,omitempty"`
	// YieldTo names a process (e.g. "ollama app.exe") that runs its own copy
	// of this app. While it runs, homebase doesn't start a copy, and stops its
	// own when that process appears: Ollama's tray app updates ollama.exe as it
	// starts, and can't while homebase's copy holds the file (the installer
	// rolled back and deleted Ollama's runtime, twice).
	YieldTo string `json:"yield_to,omitempty"`

	Autostart bool `json:"autostart"`
	// Restart: "on-failure" (default), "always", or "never".
	Restart string `json:"restart"`
	// RestartWhenUnhealthy restarts an app whose health check fails
	// UnhealthyAfter times in a row, e.g. a hung server that's still running.
	RestartWhenUnhealthy bool `json:"restart_when_unhealthy"`
	UnhealthyAfter       int  `json:"unhealthy_after"`

	// Source is optional: where the app's code lives and how to build it.
	// homebase itself never runs this; scripts/update.ps1 and update.sh do.
	Source *Source `json:"source,omitempty"`

	// Backup lists the files and folders to save each night (relative to Dir
	// unless absolute). SQLite databases are copied safely while in use.
	Backup []string `json:"backup,omitempty"`

	StandIn *StandIn `json:"stand_in,omitempty"`

	// Timings, in seconds. Zero means use the default.
	HealthIntervalSec int `json:"health_interval_sec"`
	StopTimeoutSec    int `json:"stop_timeout_sec"`
}

// Source says how to update an app from git: pull RepoDir, then run Build
// (a command and its arguments, run inside RepoDir).
type Source struct {
	RepoDir string   `json:"repo_dir"`
	Build   []string `json:"build"`
}

const (
	RestartOnFailure = "on-failure"
	RestartAlways    = "always"
	RestartNever     = "never"
)

func (a App) HealthInterval() time.Duration { return time.Duration(a.HealthIntervalSec) * time.Second }
func (a App) StopTimeout() time.Duration    { return time.Duration(a.StopTimeoutSec) * time.Second }

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// Load reads and validates the config. Relative dirs resolve against the
// config file's own folder, so the file can move with its apps.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return Config{}, err
	}
	return Parse(data, filepath.Dir(abs))
}

func Parse(data []byte, baseDir string) (Config, error) {
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}

	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8090"
	}
	if cfg.LogDir == "" {
		cfg.LogDir = "logs"
	}
	cfg.LogDir = resolve(baseDir, cfg.LogDir)
	if err := expand(&cfg.Alerts.EnvFile); err != nil {
		return Config{}, fmt.Errorf("alerts.env_file: %w", err)
	}
	if cfg.Alerts.EnvFile != "" {
		cfg.Alerts.EnvFile = resolve(baseDir, cfg.Alerts.EnvFile)
	}
	if cfg.Alerts.CrashLoopRestarts <= 0 {
		cfg.Alerts.CrashLoopRestarts = 3
	}
	if cfg.Alerts.CrashLoopWindowMin <= 0 {
		cfg.Alerts.CrashLoopWindowMin = 10
	}
	if d := cfg.Alerts.DashboardURL; d != "" {
		if u, err := url.Parse(d); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return Config{}, fmt.Errorf("alerts.dashboard_url must be an http(s) URL")
		}
	}

	if ai := cfg.AI; ai != nil {
		if ai.Ollama == "" {
			ai.Ollama = "http://127.0.0.1:11434"
		}
		if u, err := url.Parse(ai.Ollama); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") {
			return Config{}, fmt.Errorf("ai.ollama must be an http(s) address like http://127.0.0.1:11434")
		}
	}

	if p := cfg.Projects; p != nil {
		if len(p.Roots) == 0 {
			return Config{}, fmt.Errorf("projects.roots needs at least one folder")
		}
		for i, r := range p.Roots {
			p.Roots[i] = resolve(baseDir, os.ExpandEnv(r))
		}
	}

	if err := parsePeers(cfg.Peers, baseDir); err != nil {
		return Config{}, err
	}
	if err := parseBackups(&cfg, baseDir); err != nil {
		return Config{}, err
	}
	if u := cfg.Updates; u != nil && u.CheckEveryMin <= 0 {
		u.CheckEveryMin = 30
	}
	if m := cfg.Monitor; m != nil {
		if m.DiskAlertPercent <= 0 || m.DiskAlertPercent > 100 {
			m.DiskAlertPercent = 90
		}
		if m.TempAlertC <= 0 {
			m.TempAlertC = 90
		}
		if err := expandPaths(baseDir, m.Disks); err != nil {
			return Config{}, fmt.Errorf("monitor.disks: %w", err)
		}
	}

	seen := map[string]bool{}
	for i := range cfg.Apps {
		a := &cfg.Apps[i]
		if err := expandApp(a); err != nil {
			return Config{}, fmt.Errorf("app %q: %w", a.Name, err)
		}
		if !nameRe.MatchString(a.Name) {
			return Config{}, fmt.Errorf("app #%d: name %q must be lowercase letters, digits and dashes", i+1, a.Name)
		}
		if seen[a.Name] {
			return Config{}, fmt.Errorf("app %q is listed twice", a.Name)
		}
		seen[a.Name] = true

		if a.Title == "" {
			a.Title = a.Name
		}
		if a.Command == "" {
			return Config{}, fmt.Errorf("app %q: command is required", a.Name)
		}
		if a.Dir == "" {
			return Config{}, fmt.Errorf("app %q: dir is required", a.Name)
		}
		a.Dir = resolve(baseDir, a.Dir)
		if a.EnvFile != "" {
			a.EnvFile = resolve(baseDir, a.EnvFile)
		}

		switch a.Restart {
		case "":
			a.Restart = RestartOnFailure
		case RestartOnFailure, RestartAlways, RestartNever:
		default:
			return Config{}, fmt.Errorf("app %q: restart must be on-failure, always, or never", a.Name)
		}

		for field, raw := range map[string]string{"url": a.URL, "health": a.Health} {
			if raw == "" {
				continue
			}
			if u, err := url.Parse(raw); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return Config{}, fmt.Errorf("app %q: %s must be an http(s) URL", a.Name, field)
			}
		}
		if src := a.Source; src != nil {
			if src.RepoDir == "" || len(src.Build) == 0 {
				return Config{}, fmt.Errorf("app %q: source needs both repo_dir and build", a.Name)
			}
			src.RepoDir = resolve(baseDir, src.RepoDir)
		}
		if len(a.Backup) > 0 {
			if cfg.Backups == nil {
				return Config{}, fmt.Errorf("app %q: backup needs a \"backups\" section", a.Name)
			}
			for j, p := range a.Backup {
				a.Backup[j] = resolve(a.Dir, p)
				if inside(cfg.Backups.Dir, a.Backup[j]) {
					return Config{}, fmt.Errorf("app %q: backup %q contains the backups folder itself", a.Name, p)
				}
			}
		}
		if err := parseStandIn(a, cfg.Peers); err != nil {
			return Config{}, fmt.Errorf("app %q: stand_in: %w", a.Name, err)
		}
		if a.LogFile != "" {
			a.LogFile = resolve(baseDir, os.ExpandEnv(a.LogFile))
		}
		if len(a.LogSkip) > 0 && a.LogFile == "" {
			return Config{}, fmt.Errorf("app %q: log_skip only applies to a log_file", a.Name)
		}
		for _, pat := range a.LogSkip {
			if _, err := regexp.Compile(pat); err != nil {
				return Config{}, fmt.Errorf("app %q: log_skip %q isn't a valid pattern: %v", a.Name, pat, err)
			}
		}
		if a.RestartWhenUnhealthy && a.Health == "" {
			return Config{}, fmt.Errorf("app %q: restart_when_unhealthy needs a health URL", a.Name)
		}

		if a.HealthIntervalSec <= 0 {
			a.HealthIntervalSec = 15
		}
		if a.StopTimeoutSec <= 0 {
			a.StopTimeoutSec = 10
		}
		if a.UnhealthyAfter <= 0 {
			a.UnhealthyAfter = 3
		}
	}
	return cfg, nil
}

func parsePeers(p *Peers, baseDir string) error {
	if p == nil {
		return nil
	}
	if err := expand(&p.EnvFile); err != nil {
		return fmt.Errorf("peers.env_file: %w", err)
	}
	if p.EnvFile != "" {
		p.EnvFile = resolve(baseDir, p.EnvFile)
	}
	if p.Me != "" && !nameRe.MatchString(p.Me) {
		return fmt.Errorf("peers.me must be lowercase letters, digits and dashes")
	}
	seen := map[string]bool{}
	for i := range p.Machines {
		m := &p.Machines[i]
		if !nameRe.MatchString(m.Name) || seen[m.Name] {
			return fmt.Errorf("peers: name %q must be lowercase letters, digits and dashes, and used once", m.Name)
		}
		seen[m.Name] = true
		u, err := url.Parse(m.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("peer %q: url must be its dashboard's address, like http://mini:8090/", m.Name)
		}
		m.URL = strings.TrimRight(m.URL, "/") + "/"
	}
	return nil
}

func parseStandIn(a *App, peers *Peers) error {
	s := a.StandIn
	if s == nil {
		return nil
	}
	switch {
	case (s.By == "") == (s.For == ""):
		return fmt.Errorf("needs either \"by\" (at the app's home) or \"for\" (on the machine standing in)")
	case len(s.Data) == 0:
		return fmt.Errorf("needs \"data\": the files or folders the app writes")
	case peers == nil || peers.EnvFile == "":
		return fmt.Errorf("needs peers.env_file (it holds PEER_TOKEN)")
	case s.For != "" && !slices.ContainsFunc(peers.Machines, func(p Peer) bool { return p.Name == s.For }):
		return fmt.Errorf("%q isn't in peers.machines", s.For)
	case s.For != "" && a.Autostart:
		return fmt.Errorf("it runs only while %s is away, so autostart must be off", s.For)
	}
	if s.AfterMin == 0 {
		s.AfterMin = 10
	}
	if s.AfterMin < 3 {
		return fmt.Errorf("after_min must be at least 3")
	}
	for i := range s.Data {
		s.Data[i] = resolve(a.Dir, s.Data[i])
	}
	return nil
}

func parseBackups(cfg *Config, baseDir string) error {
	b := cfg.Backups
	if b == nil {
		return nil
	}
	if b.Dir == "" {
		b.Dir = "backups"
	}
	if err := expand(&b.Dir); err != nil {
		return fmt.Errorf("backups.dir: %w", err)
	}
	b.Dir = resolve(baseDir, b.Dir)
	if err := expandPaths(baseDir, b.CopyTo); err != nil {
		return fmt.Errorf("backups.copy_to: %w", err)
	}
	if b.At == "" {
		b.At = "03:30"
	}
	if _, err := time.Parse("15:04", b.At); err != nil {
		return fmt.Errorf("backups.at must be a time like 03:30")
	}
	if b.KeepDays <= 0 {
		b.KeepDays = 14
	}
	if (len(b.CopyToPeers) > 0 || b.AcceptBackups) && (cfg.Peers == nil || cfg.Peers.EnvFile == "") {
		return fmt.Errorf("backups: sharing them with other machines needs peers.env_file (it holds PEER_TOKEN)")
	}
	for _, name := range b.CopyToPeers {
		if !slices.ContainsFunc(cfg.Peers.Machines, func(p Peer) bool { return p.Name == name }) {
			return fmt.Errorf("backups.copy_to_peers: %q isn't in peers.machines", name)
		}
	}
	return nil
}

func expandPaths(baseDir string, paths []string) error {
	for i := range paths {
		if err := expand(&paths[i]); err != nil {
			return err
		}
		paths[i] = resolve(baseDir, paths[i])
	}
	return nil
}

// inside reports whether path is dir itself or somewhere under it.
func inside(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

var varRe = regexp.MustCompile(`\$\{(\w+)\}`)

// expand replaces each ${VAR} in s from homebase's own environment. Only that
// form: a bare $ is left alone. An unset variable is an error, since an empty
// one would quietly turn ${HOME}/apps into /apps.
func expand(s *string) error {
	var missing string
	*s = varRe.ReplaceAllStringFunc(*s, func(m string) string {
		name := m[2 : len(m)-1]
		v, ok := os.LookupEnv(name)
		if !ok {
			missing = name
		}
		return v
	})
	if missing != "" {
		return fmt.Errorf("the environment variable %s isn't set", missing)
	}
	return nil
}

// expandApp expands an app's paths and command lines, so one config works
// whatever the account is called. (scripts/update.ps1 reads the JSON itself
// and doesn't expand, so keep to plain paths on Windows.)
func expandApp(a *App) error {
	fields := []*string{&a.Dir, &a.Command, &a.EnvFile}
	if a.StandIn != nil {
		for i := range a.StandIn.Data {
			fields = append(fields, &a.StandIn.Data[i])
		}
	}
	for k, v := range a.Env {
		if err := expand(&v); err != nil {
			return err
		}
		a.Env[k] = v
	}
	for i := range a.Backup {
		fields = append(fields, &a.Backup[i])
	}
	for i := range a.Args {
		fields = append(fields, &a.Args[i])
	}
	if a.Source != nil {
		fields = append(fields, &a.Source.RepoDir)
		for i := range a.Source.Build {
			fields = append(fields, &a.Source.Build[i])
		}
	}
	for _, f := range fields {
		if err := expand(f); err != nil {
			return err
		}
	}
	return nil
}

func resolve(base, p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

// ReadEnvFile parses KEY=VALUE lines. Blank lines and # comments are
// ignored, and surrounding quotes on the value are removed.
func ReadEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	env := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			// Don't echo the line: it may contain a secret.
			return nil, fmt.Errorf("%s line %d: expected KEY=VALUE", filepath.Base(path), n)
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && (val[0] == '"' || val[0] == '\'') && val[len(val)-1] == val[0] {
			val = val[1 : len(val)-1]
		}
		env[key] = val
	}
	return env, sc.Err()
}
