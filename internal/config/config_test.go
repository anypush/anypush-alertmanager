package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestEnvAloneIsEnough(t *testing.T) {
	dir := t.TempDir()
	c, err := Load("", envOf(map[string]string{
		"ANYPUSH_STATE_DIR": dir, "ANYPUSH_WEBHOOK_TOKEN": "t", "ANYPUSH_ACK_SLICE": "2m",
		"ANYPUSH_CHOICES": "Ack,Snooze 1h", "ANYPUSH_RING_CRITICAL": "false",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != dir || c.Webhook.Token != "t" || time.Duration(c.Ack.Slice) != 2*time.Minute ||
		strings.Join(c.Choices, "|") != "Ack|Snooze 1h" || *c.RingCritical || c.Listen != "127.0.0.1:9097" ||
		c.Anypush.URL != "https://anypush.app" || !strings.HasPrefix(c.Anypush.Name, "Alertmanager (") {
		t.Fatalf("%+v", c)
	}
	if !*c.Agent.FollowupSensitive {
		t.Fatal("follow-ups must be sensitive by default")
	}
}

func TestUnknownYAMLKeyIsAnError(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yml")
	_ = os.WriteFile(p, []byte("ack:\n  slise: 15m\n"), 0o600)
	if _, err := Load(p, envOf(nil)); err == nil || !strings.Contains(err.Error(), "slise") {
		t.Fatalf("err %v", err)
	}
}

func TestBadValuesAreNamed(t *testing.T) {
	for env, want := range map[string]string{
		"ANYPUSH_ACK_MODE":  "ack mode",
		"ANYPUSH_ACK_SLICE": "ANYPUSH_ACK_SLICE",
		"ANYPUSH_CHOICES":   "longer than 32",
	} {
		v := map[string]string{"ANYPUSH_STATE_DIR": t.TempDir(), "ANYPUSH_ACK_MODE": "auto"}
		switch env {
		case "ANYPUSH_ACK_MODE":
			v[env] = "sometimes"
		case "ANYPUSH_ACK_SLICE":
			v[env] = "soon"
		case "ANYPUSH_CHOICES":
			v[env] = strings.Repeat("a", 33)
		}
		if _, err := Load("", envOf(v)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", env, err)
		}
	}
}

func TestInitTokenIsFoundByServe(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "webhook-token"), []byte("abc\n"), 0o600)
	c, err := Load("", envOf(map[string]string{"ANYPUSH_STATE_DIR": dir}))
	if err != nil {
		t.Fatal(err)
	}
	tok, err := Secret(c.Webhook.Token, c.Webhook.TokenFile)
	if err != nil || tok != "abc" || !c.HasWebhookAuth() {
		t.Fatalf("%q %v", tok, err)
	}
	// An explicit username wins over the file.
	c, _ = Load("", envOf(map[string]string{"ANYPUSH_STATE_DIR": dir, "ANYPUSH_WEBHOOK_USERNAME": "am"}))
	if c.Webhook.TokenFile != "" {
		t.Fatal("token file used next to basic auth")
	}
}

func TestStateDirDefaults(t *testing.T) {
	if d := DefaultStateDir(envOf(map[string]string{"STATE_DIRECTORY": "/var/lib/x"})); d != "/var/lib/x" {
		t.Fatal(d)
	}
	if d := DefaultStateDir(envOf(map[string]string{"HOME": "/home/u"})); d != "/home/u/.local/state/anypush-alertmanager" {
		t.Fatal(d)
	}
	if d := DefaultStateDir(envOf(nil)); d != "/var/lib/anypush-alertmanager" {
		t.Fatal(d)
	}
}

func TestDefaultNameLeavesOutAContainerID(t *testing.T) {
	for host, want := range map[string]string{
		"sysmon-01":                "Alertmanager (sysmon-01)",
		"c4f09cd5d93d":             "Alertmanager",
		"":                         "Alertmanager",
		strings.Repeat("ab12", 16): "Alertmanager",
		"deadbeefcafe-1":           "Alertmanager (deadbeefcafe-1)",
	} {
		if got := DefaultName("Alertmanager", host); got != want {
			t.Errorf("DefaultName(%q) = %q, want %q", host, got, want)
		}
	}
	if got := DefaultName("Grafana", "prod-01"); got != "Grafana (prod-01)" {
		t.Errorf("with Grafana: %q", got)
	}
	for name, want := range map[string]string{"Alertmanager (sysmon-01)": "sysmon-01", "Grafana (prod (eu))": "prod (eu)",
		"Grafana (a (b)": "a (b", "Alertmanager": "Alertmanager", "Alertmanager (fleet monitor)": "fleet monitor"} {
		if got := HostOfName(name); got != want {
			t.Errorf("HostOfName(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCredentialsNeedTheirAddress(t *testing.T) {
	for env, want := range map[string]string{
		"ANYPUSH_GRAFANA_TOKEN":         "GRAFANA_URL",
		"ANYPUSH_ALERTMANAGER_PASSWORD": "ALERTMANAGER_URL",
		"ANYPUSH_AGENT_TIMEOUT":         "15m",
		"ANYPUSH_AGENT_ENV":             "ANYPUSH_",
	} {
		v := map[string]string{"ANYPUSH_STATE_DIR": t.TempDir()}
		switch env {
		case "ANYPUSH_AGENT_TIMEOUT":
			v[env] = "1h"
		case "ANYPUSH_AGENT_ENV":
			v[env] = "PATH,ANYPUSH_WATCHDOG_URL"
		default:
			v[env] = "secret"
		}
		if _, err := Load("", envOf(v)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", env, err)
		}
	}
	c, err := Load("", envOf(map[string]string{"ANYPUSH_STATE_DIR": t.TempDir(), "ANYPUSH_GRAFANA_URL": "http://g:3000",
		"ANYPUSH_GRAFANA_TOKEN": "secret", "ANYPUSH_AGENT_ENV": "RESTART_CMD, SERVICE_LABEL"}))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.Agent.Env, "|") != "RESTART_CMD|SERVICE_LABEL" {
		t.Fatalf("env %q", c.Agent.Env)
	}
}
