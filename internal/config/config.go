// Package config reads the bridge's settings: environment variables, and an optional YAML file under them.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/anypush/anypush-alertmanager/internal/bridge"
)

// Config is every setting. The YAML file has the same shape; an environment variable wins over the file.
type Config struct {
	Anypush struct {
		URL  string `yaml:"url"`  // ANYPUSH_URL, default https://anypush.app
		Name string `yaml:"name"` // ANYPUSH_NAME, default "Alertmanager (<host>)", "Grafana (<host>)" with grafana.url
	} `yaml:"anypush"`
	StateDir string `yaml:"state_dir"` // ANYPUSH_STATE_DIR
	Listen   string `yaml:"listen"`    // ANYPUSH_LISTEN, default 127.0.0.1:9097
	Webhook  struct {
		Token               string `yaml:"token"`                 // ANYPUSH_WEBHOOK_TOKEN
		TokenFile           string `yaml:"token_file"`            // ANYPUSH_WEBHOOK_TOKEN_FILE
		Username            string `yaml:"username"`              // ANYPUSH_WEBHOOK_USERNAME
		Password            string `yaml:"password"`              // ANYPUSH_WEBHOOK_PASSWORD
		PasswordFile        string `yaml:"password_file"`         // ANYPUSH_WEBHOOK_PASSWORD_FILE
		HMACSecret          string `yaml:"hmac_secret"`           // ANYPUSH_WEBHOOK_HMAC_SECRET: Grafana's webhook HMAC secret
		HMACFile            string `yaml:"hmac_secret_file"`      // ANYPUSH_WEBHOOK_HMAC_SECRET_FILE
		HMACHeader          string `yaml:"hmac_header"`           // ANYPUSH_WEBHOOK_HMAC_HEADER, default X-Grafana-Alerting-Signature
		HMACTimestampHeader string `yaml:"hmac_timestamp_header"` // ANYPUSH_WEBHOOK_HMAC_TIMESTAMP_HEADER: when Grafana sets one
		TLSCert             string `yaml:"tls_cert"`              // ANYPUSH_WEBHOOK_TLS_CERT
		TLSKey              string `yaml:"tls_key"`               // ANYPUSH_WEBHOOK_TLS_KEY
	} `yaml:"webhook"`
	Alertmanager struct {
		URL          string `yaml:"url"`           // ANYPUSH_ALERTMANAGER_URL; required with credentials; else the webhook's externalURL
		Username     string `yaml:"username"`      // ANYPUSH_ALERTMANAGER_USERNAME
		Password     string `yaml:"password"`      // ANYPUSH_ALERTMANAGER_PASSWORD
		PasswordFile string `yaml:"password_file"` // ANYPUSH_ALERTMANAGER_PASSWORD_FILE
	} `yaml:"alertmanager"`
	Grafana struct {
		URL       string `yaml:"url"`        // ANYPUSH_GRAFANA_URL; required with a token; else the webhook's externalURL, without the token
		Token     string `yaml:"token"`      // ANYPUSH_GRAFANA_TOKEN, a service account token
		TokenFile string `yaml:"token_file"` // ANYPUSH_GRAFANA_TOKEN_FILE
	} `yaml:"grafana"`
	Prometheus struct {
		URL string `yaml:"url"` // ANYPUSH_PROMETHEUS_URL: draws a chart for each alert
	} `yaml:"prometheus"`
	Ack struct {
		Mode  string   `yaml:"mode"`  // ANYPUSH_ACK_MODE: auto, silence, local
		Slice Duration `yaml:"slice"` // ANYPUSH_ACK_SLICE, default 15m
		Max   Duration `yaml:"max"`   // ANYPUSH_ACK_MAX, default 8h
	} `yaml:"ack"`
	Choices      []string `yaml:"choices"`       // ANYPUSH_CHOICES, comma separated
	Expires      Duration `yaml:"expires"`       // ANYPUSH_EXPIRES, default 24h
	RingCritical *bool    `yaml:"ring_critical"` // ANYPUSH_RING_CRITICAL, default true
	StormCap     int      `yaml:"storm_cap"`     // ANYPUSH_STORM_CAP, default 20
	Watchdog     struct {
		URL       string `yaml:"url"`       // ANYPUSH_WATCHDOG_URL: a plain channel's address, a secret
		URLFile   string `yaml:"url_file"`  // ANYPUSH_WATCHDOG_URL_FILE
		Alertname string `yaml:"alertname"` // ANYPUSH_WATCHDOG_ALERTNAME, default Watchdog
	} `yaml:"watchdog"`
	Agent struct {
		URL               string   `yaml:"url"`                // ANYPUSH_AGENT_URL: a webhook
		Secret            string   `yaml:"secret"`             // ANYPUSH_AGENT_SECRET
		SecretFile        string   `yaml:"secret_file"`        // ANYPUSH_AGENT_SECRET_FILE
		Command           []string `yaml:"command"`            // ANYPUSH_AGENT_COMMAND: a JSON array, or words
		Timeout           Duration `yaml:"timeout"`            // ANYPUSH_AGENT_TIMEOUT, default 10m, at most 15m
		Env               []string `yaml:"env"`                // ANYPUSH_AGENT_ENV: names passed on to a command, comma separated
		FollowupSensitive *bool    `yaml:"followup_sensitive"` // ANYPUSH_AGENT_FOLLOWUP_SENSITIVE, default true
		FollowupLimit     int      `yaml:"followup_limit"`     // ANYPUSH_AGENT_FOLLOWUP_LIMIT, default 3
	} `yaml:"agent"`
	Profiles []bridge.Profile `yaml:"profiles"`
	Log      struct {
		Level  string `yaml:"level"`  // ANYPUSH_LOG_LEVEL: debug, info, warn, error
		Format string `yaml:"format"` // ANYPUSH_LOG_FORMAT: json, text
	} `yaml:"log"`
}

// Duration reads "15m" in YAML.
type Duration time.Duration

// UnmarshalYAML reads a Go duration.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %v", n.Line, err)
	}
	*d = Duration(v)
	return nil
}

// Load reads the file named by ANYPUSH_CONFIG (or path, when given), then the environment.
func Load(path string, env func(string) string) (*Config, error) {
	if env == nil {
		env = os.Getenv
	}
	c := &Config{}
	if path == "" {
		path = env("ANYPUSH_CONFIG")
	}
	if path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(c); err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
	}
	var errs []error
	str := func(dst *string, name string) {
		if v := env(name); v != "" {
			*dst = v
		}
	}
	dur := func(dst *Duration, name string) {
		if v := env(name); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %v", name, err))
				return
			}
			*dst = Duration(d)
		}
	}
	boolp := func(dst **bool, name string) {
		if v := env(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %v", name, err))
				return
			}
			*dst = &b
		}
	}
	num := func(dst *int, name string) {
		if v := env(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %v", name, err))
				return
			}
			*dst = n
		}
	}
	str(&c.Anypush.URL, "ANYPUSH_URL")
	str(&c.Anypush.Name, "ANYPUSH_NAME")
	str(&c.StateDir, "ANYPUSH_STATE_DIR")
	str(&c.Listen, "ANYPUSH_LISTEN")
	str(&c.Webhook.Token, "ANYPUSH_WEBHOOK_TOKEN")
	str(&c.Webhook.TokenFile, "ANYPUSH_WEBHOOK_TOKEN_FILE")
	str(&c.Webhook.Username, "ANYPUSH_WEBHOOK_USERNAME")
	str(&c.Webhook.Password, "ANYPUSH_WEBHOOK_PASSWORD")
	str(&c.Webhook.PasswordFile, "ANYPUSH_WEBHOOK_PASSWORD_FILE")
	str(&c.Webhook.HMACSecret, "ANYPUSH_WEBHOOK_HMAC_SECRET")
	str(&c.Webhook.HMACFile, "ANYPUSH_WEBHOOK_HMAC_SECRET_FILE")
	str(&c.Webhook.HMACHeader, "ANYPUSH_WEBHOOK_HMAC_HEADER")
	str(&c.Webhook.HMACTimestampHeader, "ANYPUSH_WEBHOOK_HMAC_TIMESTAMP_HEADER")
	str(&c.Webhook.TLSCert, "ANYPUSH_WEBHOOK_TLS_CERT")
	str(&c.Webhook.TLSKey, "ANYPUSH_WEBHOOK_TLS_KEY")
	str(&c.Alertmanager.URL, "ANYPUSH_ALERTMANAGER_URL")
	str(&c.Alertmanager.Username, "ANYPUSH_ALERTMANAGER_USERNAME")
	str(&c.Alertmanager.Password, "ANYPUSH_ALERTMANAGER_PASSWORD")
	str(&c.Alertmanager.PasswordFile, "ANYPUSH_ALERTMANAGER_PASSWORD_FILE")
	str(&c.Grafana.URL, "ANYPUSH_GRAFANA_URL")
	str(&c.Grafana.Token, "ANYPUSH_GRAFANA_TOKEN")
	str(&c.Grafana.TokenFile, "ANYPUSH_GRAFANA_TOKEN_FILE")
	str(&c.Prometheus.URL, "ANYPUSH_PROMETHEUS_URL")
	str(&c.Ack.Mode, "ANYPUSH_ACK_MODE")
	dur(&c.Ack.Slice, "ANYPUSH_ACK_SLICE")
	dur(&c.Ack.Max, "ANYPUSH_ACK_MAX")
	if v := env("ANYPUSH_CHOICES"); v != "" {
		c.Choices = nil
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.Choices = append(c.Choices, s)
			}
		}
	}
	dur(&c.Expires, "ANYPUSH_EXPIRES")
	boolp(&c.RingCritical, "ANYPUSH_RING_CRITICAL")
	num(&c.StormCap, "ANYPUSH_STORM_CAP")
	str(&c.Watchdog.URL, "ANYPUSH_WATCHDOG_URL")
	str(&c.Watchdog.URLFile, "ANYPUSH_WATCHDOG_URL_FILE")
	str(&c.Watchdog.Alertname, "ANYPUSH_WATCHDOG_ALERTNAME")
	str(&c.Agent.URL, "ANYPUSH_AGENT_URL")
	str(&c.Agent.Secret, "ANYPUSH_AGENT_SECRET")
	str(&c.Agent.SecretFile, "ANYPUSH_AGENT_SECRET_FILE")
	if v := strings.TrimSpace(env("ANYPUSH_AGENT_COMMAND")); v != "" {
		if strings.HasPrefix(v, "[") {
			if err := json.Unmarshal([]byte(v), &c.Agent.Command); err != nil {
				errs = append(errs, fmt.Errorf("ANYPUSH_AGENT_COMMAND: %v", err))
			}
		} else {
			c.Agent.Command = strings.Fields(v)
		}
	}
	dur(&c.Agent.Timeout, "ANYPUSH_AGENT_TIMEOUT")
	if v := env("ANYPUSH_AGENT_ENV"); v != "" {
		c.Agent.Env = nil
		for _, s := range strings.Split(v, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.Agent.Env = append(c.Agent.Env, s)
			}
		}
	}
	boolp(&c.Agent.FollowupSensitive, "ANYPUSH_AGENT_FOLLOWUP_SENSITIVE")
	num(&c.Agent.FollowupLimit, "ANYPUSH_AGENT_FOLLOWUP_LIMIT")
	str(&c.Log.Level, "ANYPUSH_LOG_LEVEL")
	str(&c.Log.Format, "ANYPUSH_LOG_FORMAT")
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	c.fill(env)
	return c, c.check()
}

// DefaultName is the name shown in the app: "<sender> (<host>)", or the plain sender when the host name says nothing
// a person would recognise, such as the container ID Docker and Podman give a container as its host name. The sender
// is "Grafana" when Grafana is configured, else "Alertmanager": the app shows that product's logo beside the name.
func DefaultName(sender, host string) string {
	if host == "" || isContainerID(host) {
		return sender
	}
	return sender + " (" + host + ")"
}

// HostOfName is the host in a name DefaultName made, or the name itself when it has no "(host)".
func HostOfName(name string) string {
	if i := strings.Index(name, " ("); i >= 0 && strings.HasSuffix(name, ")") {
		return name[i+2 : len(name)-1]
	}
	return name
}

func isContainerID(h string) bool {
	if len(h) != 12 && len(h) != 64 {
		return false
	}
	for _, r := range h {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func (c *Config) fill(env func(string) string) {
	if c.Anypush.URL == "" {
		c.Anypush.URL = "https://anypush.app"
	}
	c.Anypush.URL = strings.TrimRight(c.Anypush.URL, "/")
	if c.Anypush.Name == "" {
		host, _ := os.Hostname()
		sender := "Alertmanager"
		if c.Grafana.URL != "" {
			sender = "Grafana"
		}
		c.Anypush.Name = DefaultName(sender, host)
	}
	if c.StateDir == "" {
		c.StateDir = DefaultStateDir(env)
	}
	// init writes the token here; serve finds it without another setting.
	if c.Webhook.Token == "" && c.Webhook.TokenFile == "" && c.Webhook.Username == "" {
		if p := filepath.Join(c.StateDir, "webhook-token"); fileExists(p) {
			c.Webhook.TokenFile = p
		}
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:9097"
	}
	if c.Ack.Mode == "" {
		c.Ack.Mode = bridge.ModeAuto
	}
	if c.RingCritical == nil {
		t := true
		c.RingCritical = &t
	}
	if c.Agent.FollowupSensitive == nil {
		t := true
		c.Agent.FollowupSensitive = &t
	}
	if c.Log.Level == "" {
		c.Log.Level = "info"
	}
	if c.Log.Format == "" {
		c.Log.Format = "json"
	}
}

// DefaultStateDir is where the bridge keeps its state when nothing says otherwise.
func DefaultStateDir(env func(string) string) string {
	if d := env("STATE_DIRECTORY"); d != "" { // systemd StateDirectory=
		return d
	}
	if d := env("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "anypush-alertmanager")
	}
	if h := env("HOME"); h != "" && h != "/" {
		return filepath.Join(h, ".local", "state", "anypush-alertmanager")
	}
	return "/var/lib/anypush-alertmanager"
}

func (c *Config) check() error {
	var errs []error
	switch c.Ack.Mode {
	case bridge.ModeAuto, bridge.ModeSilence, bridge.ModeLocal:
	default:
		errs = append(errs, fmt.Errorf("ack mode %q: use auto, silence or local", c.Ack.Mode))
	}
	if c.Webhook.Token != "" && c.Webhook.TokenFile != "" {
		errs = append(errs, errors.New("set the webhook token or its file, not both"))
	}
	if c.Webhook.HMACSecret != "" && c.Webhook.HMACFile != "" {
		errs = append(errs, errors.New("set the HMAC secret or its file, not both"))
	}
	if (c.Webhook.TLSCert == "") != (c.Webhook.TLSKey == "") {
		errs = append(errs, errors.New("TLS needs both a certificate and a key"))
	}
	if c.Agent.URL != "" && len(c.Agent.Command) > 0 {
		errs = append(errs, errors.New("the agent is a webhook or a command, not both"))
	}
	if c.Agent.URL != "" && c.Agent.Secret == "" && c.Agent.SecretFile == "" {
		errs = append(errs, errors.New("the agent webhook needs a secret to sign with"))
	}
	if len(c.Choices) > 8 {
		errs = append(errs, errors.New("at most 8 choices"))
	}
	for _, ch := range c.Choices {
		if len([]rune(ch)) > 32 {
			errs = append(errs, fmt.Errorf("choice %q is longer than 32 characters", ch))
		}
	}
	if time.Duration(c.Agent.Timeout) > 15*time.Minute {
		errs = append(errs, errors.New("agent timeout over 15m"))
	}
	for _, k := range c.Agent.Env {
		if strings.HasPrefix(k, "ANYPUSH_") {
			errs = append(errs, fmt.Errorf("agent env %s: the bridge's own settings are never passed to the agent", k))
		}
	}
	// A credential only ever goes to an address set here, never to one a webhook names (its externalURL).
	if (c.Grafana.Token != "" || c.Grafana.TokenFile != "") && c.Grafana.URL == "" {
		errs = append(errs, errors.New("a Grafana token needs ANYPUSH_GRAFANA_URL: the token is never sent to an address a webhook names"))
	}
	if (c.Alertmanager.Username != "" || c.Alertmanager.Password != "" || c.Alertmanager.PasswordFile != "") && c.Alertmanager.URL == "" {
		errs = append(errs, errors.New("the Alertmanager username or password needs ANYPUSH_ALERTMANAGER_URL: it is never sent to an address a webhook names"))
	}
	if c.Ack.Slice != 0 && time.Duration(c.Ack.Slice) < time.Minute {
		errs = append(errs, errors.New("ack slice under a minute"))
	}
	return errors.Join(errs...)
}

// Secret reads a value that may come from a file.
func Secret(value, file string) (string, error) {
	if file == "" {
		return value, nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

// HasWebhookAuth says whether the webhook asks for credentials.
func (c *Config) HasWebhookAuth() bool {
	return c.Webhook.Token != "" || c.Webhook.TokenFile != "" || c.Webhook.Username != "" ||
		c.Webhook.HMACSecret != "" || c.Webhook.HMACFile != ""
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.Mode().IsRegular()
}
