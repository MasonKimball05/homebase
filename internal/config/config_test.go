package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDefaultsAndRelativePaths(t *testing.T) {
	base := filepath.FromSlash("/srv/homebase")
	cfg, err := Parse([]byte(`{"apps":[{"name":"web","dir":"apps/web","command":"web.exe","env_file":"secrets/web.env"}]}`), base)
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Apps[0]
	if cfg.Listen != "127.0.0.1:8090" || cfg.LogDir != filepath.Join(base, "logs") {
		t.Errorf("config defaults: %+v", cfg)
	}
	if a.Title != "web" || a.Restart != RestartOnFailure || a.HealthIntervalSec != 15 || a.StopTimeoutSec != 10 || a.UnhealthyAfter != 3 {
		t.Errorf("app defaults: %+v", a)
	}
	if a.Dir != filepath.Join(base, "apps", "web") || a.EnvFile != filepath.Join(base, "secrets", "web.env") {
		t.Errorf("paths not resolved against the config's folder: %q %q", a.Dir, a.EnvFile)
	}
}

func TestInvalidConfigs(t *testing.T) {
	cases := map[string]string{
		"bad name":              `{"apps":[{"name":"My App","dir":"d","command":"c"}]}`,
		"duplicate":             `{"apps":[{"name":"a","dir":"d","command":"c"},{"name":"a","dir":"d","command":"c"}]}`,
		"no command":            `{"apps":[{"name":"a","dir":"d"}]}`,
		"no dir":                `{"apps":[{"name":"a","command":"c"}]}`,
		"bad restart":           `{"apps":[{"name":"a","dir":"d","command":"c","restart":"sometimes"}]}`,
		"bad health url":        `{"apps":[{"name":"a","dir":"d","command":"c","health":"localhost:5206"}]}`,
		"unhealthy no health":   `{"apps":[{"name":"a","dir":"d","command":"c","restart_when_unhealthy":true}]}`,
		"typo'd key":            `{"apps":[{"name":"a","dir":"d","command":"c","autostrat":true}]}`,
		"source without build":  `{"apps":[{"name":"a","dir":"d","command":"c","source":{"repo_dir":"r"}}]}`,
		"log_skip, no log_file": `{"apps":[{"name":"a","dir":"d","command":"c","log_skip":["x"]}]}`,
		"bad log_skip":          `{"apps":[{"name":"a","dir":"d","command":"c","log_file":"l.log","log_skip":["(unclosed"]}]}`,
		"empty project roots":   `{"projects":{"roots":[]},"apps":[]}`,
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(input), "/x"); err == nil {
				t.Error("expected an error")
			}
		})
	}
}

func TestReadEnvFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "app.env")
	content := "# secrets\n\nANTHROPIC_API_KEY=\"sk-ant-test\"\nexport MODE='prod'\nEMPTY=\nURL=http://x/?a=b\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := ReadEnvFile(p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ANTHROPIC_API_KEY": "sk-ant-test", "MODE": "prod", "EMPTY": "", "URL": "http://x/?a=b"}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("%s = %q, want %q", k, env[k], v)
		}
	}
}

func TestEnvFileErrorsDontLeakSecrets(t *testing.T) {
	p := filepath.Join(t.TempDir(), "bad.env")
	os.WriteFile(p, []byte("sk-ant-SECRET-without-equals\n"), 0o600)
	_, err := ReadEnvFile(p)
	if err == nil || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

func TestNtfyURLPrecedenceAndValidation(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, "homebase.env")
	os.WriteFile(envFile, []byte("NTFY_URL=https://ntfy.sh/from-file\n"), 0o600)

	a := Alerts{NtfyURL: "https://ntfy.sh/from-config", EnvFile: envFile}
	if got, _ := a.ResolveNtfyURL(); got != "https://ntfy.sh/from-file" {
		t.Errorf("env file should beat config, got %q", got)
	}
	t.Setenv("HOMEBASE_NTFY_URL", "https://ntfy.sh/from-env")
	if got, _ := a.ResolveNtfyURL(); got != "https://ntfy.sh/from-env" {
		t.Errorf("env var should win, got %q", got)
	}

	t.Setenv("HOMEBASE_NTFY_URL", "")
	if got, err := (Alerts{}).ResolveNtfyURL(); got != "" || err != nil {
		t.Errorf("unset should mean off: %q %v", got, err)
	}
	if got, err := (Alerts{NtfyURL: "http://127.0.0.1:2586/topic"}).ResolveNtfyURL(); err != nil || got == "" {
		t.Errorf("self-hosted ntfy on localhost should be allowed over http: %v", err)
	}
	for _, bad := range []string{"http://ntfy.sh/secret-topic", "https://ntfy.sh/", "ntfy.sh/secret-topic"} {
		_, err := (Alerts{NtfyURL: bad}).ResolveNtfyURL()
		if err == nil || strings.Contains(err.Error(), "secret-topic") {
			t.Errorf("%q: err = %v", bad, err)
		}
	}
}

func TestAISection(t *testing.T) {
	cfg, err := Parse([]byte(`{"ai":{"default_model":"qwen3-coder:30b"},"apps":[]}`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AI == nil || cfg.AI.Ollama != "http://127.0.0.1:11434" || cfg.AI.DefaultModel != "qwen3-coder:30b" {
		t.Errorf("ai defaults: %+v", cfg.AI)
	}
	if cfg, _ := Parse([]byte(`{"apps":[]}`), t.TempDir()); cfg.AI != nil {
		t.Error("no ai section should mean chat is off")
	}
	for _, bad := range []string{`"localhost:11434"`, `"ftp://x"`, `"http://127.0.0.1:11434/api"`} {
		if _, err := Parse([]byte(`{"ai":{"ollama":`+bad+`},"apps":[]}`), t.TempDir()); err == nil {
			t.Errorf("ai.ollama %s should be refused", bad)
		}
	}
}

func TestExpandsVariables(t *testing.T) {
	t.Setenv("HB_HOME", "/home/me")
	cfg, err := Parse([]byte(`{"apps":[{"name":"web","dir":"${HB_HOME}/apps/web","command":"web",
		"args":["-data","${HB_HOME}/data","-price","$5"],"env_file":"${HB_HOME}/web.env",
		"source":{"repo_dir":"${HB_HOME}/projects/web","build":["go","build","-o","${HB_HOME}/apps/web/web","."]}}]}`), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := cfg.Apps[0]
	got := []string{filepath.ToSlash(a.Dir), a.Args[1], a.Args[3], filepath.ToSlash(a.EnvFile), filepath.ToSlash(a.Source.RepoDir), a.Source.Build[3]}
	want := []string{"/home/me/apps/web", "/home/me/data", "$5", "/home/me/web.env", "/home/me/projects/web", "/home/me/apps/web/web"}
	if !slices.Equal(got, want) && filepath.Separator == '/' {
		t.Errorf("got %q\nwant %q", got, want)
	}

	_, err = Parse([]byte(`{"apps":[{"name":"web","dir":"${HB_NOT_SET}/apps","command":"web"}]}`), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "HB_NOT_SET") {
		t.Errorf("an unset variable should be an error naming it, got %v", err)
	}
}
