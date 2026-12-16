// Command homebase supervises the apps hosted on this machine and serves a
// dashboard to watch and control them.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/MasonKimball05/homebase/internal/ai"
	"github.com/MasonKimball05/homebase/internal/alerts"
	"github.com/MasonKimball05/homebase/internal/away"
	"github.com/MasonKimball05/homebase/internal/backup"
	"github.com/MasonKimball05/homebase/internal/config"
	"github.com/MasonKimball05/homebase/internal/deploy"
	"github.com/MasonKimball05/homebase/internal/monitor"
	"github.com/MasonKimball05/homebase/internal/peers"
	"github.com/MasonKimball05/homebase/internal/projects"
	"github.com/MasonKimball05/homebase/internal/resources"
	"github.com/MasonKimball05/homebase/internal/standin"
	"github.com/MasonKimball05/homebase/internal/supervisor"
	"github.com/MasonKimball05/homebase/internal/web"
)

func main() {
	configPath := flag.String("config", "homebase.json", "path to config file")
	check := flag.Bool("check", false, "validate the config and exit without starting anything")
	source := flag.String("source", "", "print this app's source.repo_dir and source.build command, NUL-separated, and exit (for scripts/update.sh)")
	testAlert := flag.Bool("test-alert", false, "send a test notification and exit")
	idleReport := flag.Bool("idle-report", false, "keep away-idle.json (next to the config) up to date with how long this session has been idle; run at logon (see README, Away)")
	exportTraining := flag.String("export-training", "", "write the local model's accepted Away work to this folder as fine-tuning data (train.jsonl, heldout.jsonl) and exit; see docs/fine-tune-plan.md")
	flag.Parse()

	if *exportTraining != "" {
		if err := exportTrainingData(*configPath, *exportTraining); err != nil {
			fmt.Fprintln(os.Stderr, "homebase:", err)
			os.Exit(1)
		}
		return
	}

	if *source != "" {
		if err := printSource(*configPath, *source); err != nil {
			fmt.Fprintln(os.Stderr, "homebase:", err)
			os.Exit(1)
		}
		return
	}

	if *idleReport {
		reportIdle(*configPath)
		return
	}

	if *testAlert {
		if err := sendTestAlert(*configPath); err != nil {
			fmt.Fprintln(os.Stderr, "homebase:", err)
			os.Exit(1)
		}
		return
	}

	if *check {
		if err := checkConfig(*configPath); err != nil {
			fmt.Fprintln(os.Stderr, "homebase:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*configPath); err != nil {
		fmt.Fprintln(os.Stderr, "homebase:", err)
		os.Exit(1)
	}
}

// printSource writes where an app's code is and how to build it. NUL can't
// appear in an argument, so a shell can split this safely whatever it holds.
func printSource(configPath, name string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	var known []string
	for _, a := range cfg.Apps {
		if a.Name != name {
			known = append(known, a.Name)
			continue
		}
		if a.Source == nil {
			return fmt.Errorf("%q has no \"source\" block in %s, so there's nothing to pull or build", name, configPath)
		}
		for _, s := range append([]string{a.Source.RepoDir}, a.Source.Build...) {
			fmt.Print(s, "\x00")
		}
		return nil
	}
	return fmt.Errorf("no app named %q in %s (known: %s)", name, configPath, strings.Join(append(known, "homebase"), ", "))
}

// checkConfig validates the file and the things it points at, so a typo is
// caught before a restart rather than showing up as a crashed app.
func checkConfig(path string) error {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	problems := 0
	fmt.Printf("dashboard: %s   logs: %s\n", cfg.Listen, cfg.LogDir)
	for _, a := range cfg.Apps {
		var issues []string
		if st, err := os.Stat(a.Dir); err != nil || !st.IsDir() {
			issues = append(issues, "dir not found: "+a.Dir)
		}
		if !filepath.IsAbs(a.Command) {
			if _, err := os.Stat(filepath.Join(a.Dir, a.Command)); err != nil {
				if _, err := exec.LookPath(a.Command); err != nil {
					issues = append(issues, "command not found in dir or PATH: "+a.Command)
				}
			}
		} else if _, err := os.Stat(a.Command); err != nil {
			issues = append(issues, "command not found: "+a.Command)
		}
		if a.Source != nil {
			if _, err := os.Stat(filepath.Join(a.Source.RepoDir, ".git")); err != nil {
				issues = append(issues, "source.repo_dir is not a git clone: "+a.Source.RepoDir)
			}
		}
		if a.EnvFile != "" {
			if _, err := config.ReadEnvFile(a.EnvFile); err != nil {
				issues = append(issues, "env file: "+err.Error())
			}
		}
		for _, p := range a.Backup {
			if _, err := os.Stat(p); err != nil {
				fmt.Printf("  WARNING %s: there's nothing to back up at %s yet\n", a.Name, p)
			}
		}
		if a.StandIn != nil && a.StandIn.By != "" {
			for _, p := range a.StandIn.Data {
				if _, err := os.Stat(p); err != nil {
					fmt.Printf("  WARNING %s: there's nothing to copy at %s yet, so %s can't stand in\n", a.Name, p, a.StandIn.By)
				}
			}
		}
		mark := "ok"
		if len(issues) > 0 {
			mark = "PROBLEM"
			problems++
		}
		fmt.Printf("  %-7s %-14s %s\n", mark, a.Name, a.Title)
		for _, i := range issues {
			fmt.Printf("            - %s\n", i)
		}
	}
	if _, err := peerToken(cfg.Peers); err != nil {
		fmt.Printf("  PROBLEM %v\n", err)
		problems++
	}
	switch ntfy, err := cfg.Alerts.ResolveNtfyURL(); {
	case err != nil:
		fmt.Printf("  WARNING alerts: %v (homebase will run without alerts)\n", err)
	case ntfy == "":
		fmt.Println("  alerts: off (no ntfy URL configured)")
	default:
		fmt.Println("  alerts: on (ntfy)")
	}
	if problems > 0 {
		return fmt.Errorf("%d problem(s) in the config", problems)
	}
	fmt.Println("config OK")
	return nil
}

func sendTestAlert(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	ntfy, err := cfg.Alerts.ResolveNtfyURL()
	if err != nil {
		return err
	}
	if ntfy == "" {
		return errors.New("no ntfy URL configured (set NTFY_URL in the alerts env_file)")
	}
	host, _ := os.Hostname()
	n := alerts.Ntfy{URL: ntfy, Click: cfg.Alerts.DashboardURL}
	err = n.Notify(context.Background(), alerts.Message{
		Title:    "homebase test alert from " + host,
		Body:     "If you can read this, homebase alerts reach your phone.",
		Priority: "default",
		Tags:     "white_check_mark",
	})
	if err == nil {
		fmt.Println("test alert sent")
	}
	return err
}

func run(configPath string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}

	// Listen before starting any apps, so a second homebase (port in use)
	// exits right away instead of launching duplicate apps.
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("dashboard: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	mgr := supervisor.NewManager(cfg)
	logf := func(format string, args ...any) { log.Printf(format, args...) }
	// Before any app starts: some may have to wait for another machine.
	stand, err := newStandIns(cfg, filepath.Dir(configPath), mgr, logf)
	if err != nil {
		return err
	}
	appsDone := make(chan struct{})
	go func() {
		mgr.Run(ctx)
		close(appsDone)
	}()

	// homebase's own log: stderr plus a file, since on the desktop it runs
	// as a hidden scheduled task with nowhere to print.
	if err := os.MkdirAll(cfg.LogDir, 0o755); err == nil {
		if f, err := os.OpenFile(filepath.Join(cfg.LogDir, "homebase.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			defer f.Close()
			log.SetOutput(io.MultiWriter(os.Stderr, f))
		}
	}
	log.Printf("homebase starting: %d app(s), dashboard on %s", len(cfg.Apps), ln.Addr())

	// Alerts are optional: a bad or missing alerts config is logged, never
	// a reason to leave the apps down.
	var notifier alerts.Notifier
	switch ntfy, err := cfg.Alerts.ResolveNtfyURL(); {
	case err != nil:
		logf("alerts disabled: %v", err)
	case ntfy != "":
		notifier = alerts.Ntfy{URL: ntfy, Click: cfg.Alerts.DashboardURL}
		logf("alerts: sending to ntfy")
	}
	host, _ := os.Hostname()
	watcher := alerts.NewWatcher(mgr.Statuses, notifier, cfg.Alerts, host, logf)

	// CPU and memory for the machine and each app (a no-op on macOS).
	usage := resources.NewSampler(func() map[string]uint32 {
		roots := map[string]uint32{}
		for _, st := range mgr.Statuses() {
			if st.PID > 0 {
				roots[st.Name] = uint32(st.PID)
			}
		}
		return roots
	}, 3*time.Second)
	go usage.Run(ctx)

	dash := web.New(mgr).WithResources(usage.Latest)
	dash.WithReload(func() (supervisor.Changes, error) { return reload(configPath, cfg, mgr) })
	if err := extras(ctx, cfg, filepath.Dir(configPath), host, mgr, dash, watcher, logf); err != nil {
		return err
	}
	stand.run(ctx, dash, watcher)
	go watcher.Run(ctx)
	if cfg.AI != nil {
		// Chat with Ollama's models from the dashboard (and Loom) over Tailscale.
		proxy, err := ai.New(cfg.AI.Ollama, cfg.AI.DefaultModel)
		if err != nil {
			return err
		}
		dash = dash.WithAI(proxy)
	}
	if cfg.Projects != nil {
		// See what changed in this PC's projects from another machine; with
		// remote_edit, Loom can also open and edit them (token-protected).
		browser := projects.New(cfg.Projects.Roots)
		if cfg.Projects.RemoteEdit {
			tokenPath := filepath.Join(filepath.Dir(configPath), "remote-token.txt")
			token, err := projects.LoadOrCreateToken(tokenPath)
			if err != nil {
				return fmt.Errorf("remote editing: %w", err)
			}
			browser = browser.EnableRemote(token)
			fmt.Printf("homebase: remote editing on (token in %s)\n", tokenPath)
		}
		dash = dash.WithProjects(browser)
		if cfg.Away != nil {
			// Coding tasks while you're away: the local model, then Claude Code (internal/away).
			dir := filepath.Dir(configPath)
			ollama := cfg.Away.Ollama
			if ollama == "" && cfg.AI != nil {
				ollama = cfg.AI.Ollama
			}
			if ollama == "" {
				ollama = "http://127.0.0.1:11434"
			}
			model := cfg.Away.Model
			if model == "" {
				model = "qwen3-coder:30b"
			}
			claude := cfg.Away.Claude
			if claude == "" {
				claude = "claude"
			}
			logDir := filepath.Join(cfg.LogDir, "away")
			holdout := cfg.Away.RecallHoldout
			if holdout == 0 {
				holdout = 3
			}
			embedModel := cfg.Away.EmbedModel
			if embedModel == "" {
				embedModel = "nomic-embed-text"
			}
			steps := away.CLI{Runner: cfg.Away.Runner, ClaudePath: claude, Ollama: ollama, Model: model, LogDir: logDir, Path: cfg.Away.Path, TestCommands: slices.Collect(maps.Values(cfg.Away.Tests))}
			notify := func(title, body string) {
				if notifier != nil {
					if err := notifier.Notify(context.Background(), alerts.Message{Title: title, Body: body, Tags: "robot"}); err != nil {
						logf("away: notification: %v", err)
					}
				}
			}
			svc := away.New(away.Settings{
				Runner: cfg.Away.Runner, Worktrees: cfg.Away.Worktrees, Claude: claude, Ollama: ollama, Model: model,
				IdleMinutes: cfg.Away.IdleMinutes, Rounds: cfg.Away.Rounds, Push: cfg.Away.Push, Tests: cfg.Away.Tests,
				StatePath: filepath.Join(dir, "away.json"), ExamplesDir: filepath.Join(dir, "away-examples"), EmbedModel: embedModel, RecallHoldout: holdout, Autofill: cfg.Away.Autofill, IdlePath: filepath.Join(dir, "away-idle.json"), LogDir: logDir,
			}, browser, steps, notify, logf)
			go svc.Run(ctx)
			dash = dash.WithAway(svc)
			logf("away: queue ready (runner %s)", cfg.Away.Runner)
		}
	}
	srv := &http.Server{Handler: dash.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()

	fmt.Printf("homebase: %d app(s), dashboard on http://%s (Ctrl+C to stop everything)\n", len(cfg.Apps), ln.Addr())
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		stop()
		<-appsDone
		return err
	}
	// Don't exit until every app has been stopped.
	<-appsDone
	return nil
}

// peerToken is what lets machines leave backups with each other ("" if they don't).
func peerToken(p *config.Peers) (string, error) {
	if p == nil || p.EnvFile == "" {
		return "", nil
	}
	env, err := config.ReadEnvFile(p.EnvFile)
	if err != nil {
		return "", fmt.Errorf("peers env file: %w", err)
	}
	if len(env["PEER_TOKEN"]) < 20 {
		return "", fmt.Errorf("%s needs a PEER_TOKEN of at least 20 characters, the same on every machine", p.EnvFile)
	}
	return env["PEER_TOKEN"], nil
}

// standIns is this machine's part in running apps while their home is away:
// as the home, as the one standing in, or both. See internal/standin.
type standIns struct {
	home  *standin.Home
	guest *standin.Guest
}

func newStandIns(cfg config.Config, dir string, mgr *supervisor.Manager, logf func(string, ...any)) (standIns, error) {
	var s standIns
	if cfg.Peers == nil || cfg.Peers.EnvFile == "" {
		return s, nil // no token, so no stand-ins (config.Load sees to that)
	}
	token, err := peerToken(cfg.Peers)
	if err != nil {
		return s, err
	}
	me := cfg.Peers.Me
	if me == "" {
		host, _ := os.Hostname()
		me = strings.ToLower(host)
	}
	// Always there when there's a token: an app's stand_in can be added while
	// homebase runs (Reload config).
	if s.home, err = standin.NewHome(mgr, token, filepath.Join(dir, "standin", "home"), logf); err != nil {
		return s, err
	}
	if s.guest, err = standin.NewGuest(mgr, me, token, cfg.Peers.Machines, filepath.Join(dir, "standin", "guest"), logf); err != nil {
		return s, err
	}
	return s, errors.Join(s.home.Prepare(), s.guest.Prepare())
}

func (s standIns) run(ctx context.Context, dash *web.Server, watcher *alerts.Watcher) {
	if s.home == nil {
		return
	}
	go s.home.Run(ctx)
	go s.guest.Run(ctx)
	watcher.Also(s.home.Problems)
	watcher.Also(s.guest.Problems)
	dash.With("standin", func() any { return s.guest.View() }, s.guest)
	dash.WithRoutes(s.home)
	dash.WithStartCheck(s.guest.MayStart)
}

// extras starts the optional parts, each switched on by its own section of
// the config, and connects them to the dashboard and the phone alerts.
func extras(ctx context.Context, cfg config.Config, dir, host string, mgr *supervisor.Manager, dash *web.Server, watcher *alerts.Watcher, logf func(string, ...any)) error {
	token, err := peerToken(cfg.Peers)
	if err != nil {
		return err
	}
	if p := cfg.Peers; p != nil {
		watch := peers.New(p.Machines)
		go watch.Run(ctx)
		watcher.Also(watch.Problems)
		dash.With("peers", func() any { return watch.View() }, nil)
	}

	var backUpFirst func(context.Context, string) (string, error)
	if cfg.Backups != nil {
		var machines []config.Peer
		if cfg.Peers != nil {
			machines = cfg.Peers.Machines
		}
		saver, err := backup.New(*cfg.Backups, mgr.Configs, host, machines, token, logf)
		if err != nil {
			return fmt.Errorf("backups: %w", err)
		}
		go saver.Run(ctx)
		watcher.Also(saver.Problems)
		dash.With("backups", func() any { return saver.View() }, saver)
		backUpFirst = saver.App
	}

	if cfg.Updates != nil {
		updates := deploy.New(mgr, filepath.Join(dir, "deployed.json"), backUpFirst, logf)
		go updates.Run(ctx, cfg.Updates.CheckEvery())
		dash.With("updates", func() any { return updates.View() }, updates)
	}

	if cfg.Monitor != nil {
		mon := monitor.New(*cfg.Monitor, func() []string {
			folders := []string{dir}
			if cfg.Backups != nil {
				folders = append(folders, cfg.Backups.Dir)
			}
			for _, a := range mgr.Configs() {
				folders = append(folders, a.Dir)
			}
			return folders
		})
		go mon.Run(ctx)
		watcher.Also(mon.Problems)
		dash.With("monitor", func() any { return mon.View() }, nil)
	}
	return nil
}

// reload switches to the config as it is on disk now, restarting only the
// apps whose settings changed. Anything else in it is read once, at startup.
func reload(path string, started config.Config, mgr *supervisor.Manager) (supervisor.Changes, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return supervisor.Changes{}, err
	}
	was, now := started, cfg
	was.Apps, now.Apps = nil, nil
	if !reflect.DeepEqual(was, now) {
		return supervisor.Changes{}, web.ErrNeedsRestart
	}
	return mgr.Apply(cfg.Apps)
}

// reportIdle runs in your logon session (Windows only): homebase itself runs
// as a background task and can't see the keyboard and mouse, so this writes
// how long they've been untouched for internal/away's "when idle" mode.
// exportTrainingData: -export-training. The examples and the full transcripts
// are where the running homebase keeps them (next to the config, and in the
// log folder's away/).
func exportTrainingData(configPath, out string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	rep, err := away.ExportTraining(away.ExportOptions{
		ExamplesDir: filepath.Join(filepath.Dir(configPath), "away-examples"),
		LogDir:      filepath.Join(cfg.LogDir, "away"),
		Out:         out,
	})
	if err != nil {
		return err
	}
	fmt.Printf("%s\nWrote %s and %s.\n", rep, filepath.Join(out, "train.jsonl"), filepath.Join(out, "heldout.jsonl"))
	return nil
}

func reportIdle(configPath string) {
	path := filepath.Join(filepath.Dir(configPath), "away-idle.json")
	if _, ok := away.IdleSeconds(); !ok {
		fmt.Fprintln(os.Stderr, "homebase: can't read the idle time here (Windows only)")
		return
	}
	away.DetachConsole()
	for {
		if idle, ok := away.IdleSeconds(); ok {
			now := time.Now().Unix()
			b, _ := json.Marshal(away.IdleReport{LastInput: now - idle, Written: now})
			_ = os.WriteFile(path+".tmp", b, 0o644)
			_ = os.Rename(path+".tmp", path)
		}
		time.Sleep(20 * time.Second)
	}
}
