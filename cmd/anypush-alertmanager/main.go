// Command anypush-alertmanager sends Prometheus Alertmanager and Grafana alerts to the anypush app as questions,
// and turns the answers into silences.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/anypush/anypush-alertmanager/internal/config"
)

// Set by the release build.
var (
	version = "dev"
	commit  = ""
)

func userAgent() string { return "anypush-alertmanager/" + version }

const usage = `anypush-alertmanager sends Alertmanager and Grafana alerts to the anypush app.

Usage:
  anypush-alertmanager [serve]     run the bridge (logs in first when it is not connected)
  anypush-alertmanager login       connect to anypush: scan the QR code or type the code in the app
  anypush-alertmanager init        write the webhook token and print the Alertmanager and Grafana settings
  anypush-alertmanager doctor      check every hop and say how to fix what fails
  anypush-alertmanager test        send a sample alert; the answer is a dry run
  anypush-alertmanager status      show the connection and the open alerts
  anypush-alertmanager logout      end the connection
  anypush-alertmanager version

Flags:
  -config FILE   a YAML file (or ANYPUSH_CONFIG); environment variables win over it

Settings are environment variables starting with ANYPUSH_; see the README.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	cfgPath := fs.String("config", "", "a YAML config file")
	dry := fs.Bool("print", false, "init: print the settings without writing anything")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	switch cmd {
	case "version", "--version":
		fmt.Fprintln(stdout, strings.TrimSpace("anypush-alertmanager "+version+" "+commit))
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	cfg, err := config.Load(*cfgPath, os.Getenv)
	if err != nil {
		fmt.Fprintln(stderr, "config:", err)
		return 2
	}
	log := newLogger(cfg, stderr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a := &app{cfg: cfg, log: log, out: stdout, errw: stderr}
	switch cmd {
	case "serve":
		err = a.serve(ctx)
	case "login":
		err = a.loginCmd(ctx)
	case "logout":
		err = a.logout(ctx)
	case "status":
		err = a.status(ctx)
	case "doctor":
		var bad bool
		bad, err = a.doctor(ctx)
		if err == nil && bad {
			return 1
		}
	case "test":
		err = a.test(ctx)
	case "init":
		err = a.initCmd(ctx, *dry)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return 0
		}
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func newLogger(cfg *config.Config, w io.Writer) *slog.Logger {
	var lvl slog.Level
	_ = lvl.UnmarshalText([]byte(cfg.Log.Level))
	opts := &slog.HandlerOptions{Level: lvl}
	if cfg.Log.Format == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}
