package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anypush/anypush-alertmanager/internal/config"
	"go.yaml.in/yaml/v3"
)

// TestInitSnippetIsAValidAlertmanagerConfig wraps the printed snippet in the smallest config around it and parses
// it. With INIT_SNIPPET_OUT set, the full file is written there for `amtool check-config` (the release checklist
// runs it in the Alertmanager image).
func TestInitSnippetIsAValidAlertmanagerConfig(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	a := &app{out: &out, errw: &out, cfg: &config.Config{StateDir: dir, Listen: "0.0.0.0:9097"}}
	if err := a.initCmd(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	tok, err := os.ReadFile(filepath.Join(dir, "webhook-token"))
	if err != nil || len(strings.TrimSpace(string(tok))) < 40 {
		t.Fatalf("token %v %q", err, tok)
	}
	if st, _ := os.Stat(filepath.Join(dir, "webhook-token")); st.Mode().Perm() != 0o600 {
		t.Fatal(st.Mode())
	}
	text := out.String()
	start := strings.Index(text, "route:\n")
	end := strings.Index(text, "# Grafana")
	if start < 0 || end < start {
		t.Fatalf("no snippet in:\n%s", text)
	}
	snippet := text[start:end]
	full := strings.Replace(snippet, "route:\n  routes:", "route:\n  receiver: default\n  routes:", 1) +
		"  - name: default\n"
	var cfg struct {
		Route struct {
			Routes []struct {
				Receiver string   `yaml:"receiver"`
				GroupBy  []string `yaml:"group_by"`
				Continue bool     `yaml:"continue"`
			} `yaml:"routes"`
		} `yaml:"route"`
		Receivers []struct {
			Name     string `yaml:"name"`
			Webhooks []struct {
				URL          string `yaml:"url"`
				SendResolved bool   `yaml:"send_resolved"`
				HTTP         struct {
					Authorization struct {
						CredentialsFile string `yaml:"credentials_file"`
					} `yaml:"authorization"`
				} `yaml:"http_config"`
			} `yaml:"webhook_configs"`
		} `yaml:"receivers"`
	}
	if err := yaml.Unmarshal([]byte(full), &cfg); err != nil {
		t.Fatalf("%v\n%s", err, full)
	}
	r := cfg.Route.Routes
	if len(r) != 2 || !r[0].Continue || !r[1].Continue || len(r[1].GroupBy) == 0 {
		t.Fatalf("routes %+v", r)
	}
	w := cfg.Receivers[0].Webhooks[0]
	if !strings.HasSuffix(w.URL, ":9097/webhook") || !w.SendResolved || w.HTTP.Authorization.CredentialsFile != filepath.Join(dir, "webhook-token") {
		t.Fatalf("webhook %+v", w)
	}
	if p := os.Getenv("INIT_SNIPPET_OUT"); p != "" {
		full = strings.ReplaceAll(full, filepath.Join(dir, "webhook-token"), "/etc/alertmanager/webhook-token")
		if err := os.WriteFile(p, []byte(full), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
