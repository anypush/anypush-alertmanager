# Agent hooks

The bridge calls a hook when someone types a reply to an alert, and again when they answer a question the hook
asked. The request and answer formats are in [DESIGN.md](../../DESIGN.md#the-agent-hook).

## restart-hook.py: look first, act after approval

A command hook in Python with no dependencies. On an instruction it reports what it found, optionally by asking a
headless coding agent with read-only tools, then asks "Restart checkout?". It restarts only after "Restart" is
tapped in the app with the phone unlocked.

```sh
ANYPUSH_AGENT_COMMAND='["/usr/local/bin/restart-hook.py"]'
RESTART_CMD='["docker", "restart", "{service}"]'
AGENT_CMD='["my-agent", "--print", "--read-only"]'     # optional
ANYPUSH_AGENT_ENV=RESTART_CMD,AGENT_CMD,SERVICE_LABEL   # the bridge passes on only these and PATH, HOME, LANG and the like
```

The service name comes from the alert's `service` label. Labels are written by whoever controls your metrics, so
the hook accepts only a plain name and never passes it to a shell. Give the account that runs the hook the right
to restart those services and nothing more.

With rootless Podman and the bridge under systemd, start the restart in its own scope. Otherwise the restarted
container's monitor process joins the bridge's unit, and stopping the bridge stops that container too:

```sh
RESTART_CMD='["systemd-run", "--user", "--scope", "--quiet", "podman", "restart", "{service}"]'
```

## n8n-workflow.json: a signed webhook into n8n

Import it in n8n, set `ANYPUSH_AGENT_SECRET` and `NODE_FUNCTION_ALLOW_BUILTIN=crypto` in n8n's environment, and
point the bridge at the production webhook URL:

```sh
ANYPUSH_AGENT_URL=https://n8n.example.com/webhook/anypush-alert
ANYPUSH_AGENT_SECRET_FILE=/run/secrets/agent-secret     # the same value as n8n's ANYPUSH_AGENT_SECRET
```

The workflow checks the signature and the timestamp, then answers. Put your own steps in the Code node, such as
opening a ticket or calling a runbook service.
