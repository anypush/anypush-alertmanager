# anypush for Prometheus Alertmanager and Grafana

Get your alerts on your phone, acknowledge them with one tap, and hand one to your agent with a typed sentence.
It works with [anypush](https://anypush.app), an app for Android and iPhone.

![An alert reaches the bridge, the phone asks with a chart and two answers, Ack is tapped, and Alertmanager shows a silence created via anypush.](docs/img/ack-loop.gif)

<sub>Real screens from one alert on 13 Dec 2026: the phone, and the Alertmanager it acked. Name hidden.</sub>

- **Ack from the lock screen.** Each alert group arrives as one question with **Ack** and **Snooze 1h**. Ack
  silences the group in Alertmanager (or Grafana) for as long as it fires, and the phone says who took it.
- **Nothing listens on the internet.** The bridge only makes outbound HTTPS calls to anypush.app, so it runs
  behind NAT and in clusters with no ingress.
- **Share it with your rotation.** Share the bridge in the app with up to 10 people. Everyone gets the alert, the
  first answer wins, and the other phones clear and show who answered.
- **Hand it to your agent.** Type "find out why" in the reply field. Your agent gets the alert, and it asks on
  your phone before it changes anything.
- **It tells you when alerting is down.** Alertmanager's Watchdog alert keeps a heartbeat channel quiet. If
  Prometheus, Alertmanager, the bridge or the network stops, the phone says so. That channel needs Plus.
- **A picture of the problem.** Each alert carries a one-hour chart of the rule's metric with its threshold, or
  the Grafana panel.

## Two ways in

| | Time | What you get |
|---|---|---|
| **A channel address** | 10 seconds | Notifications only. Paste an address into Alertmanager or Grafana. Nothing to run. |
| **The bridge** (this repository) | 60 seconds | Everything above: Ack and Snooze as silences, a reply to your agent, team, watchdog, charts. |

### 10 seconds: a channel address, notifications only

In the app, make a channel and copy its address. Add `/alertmanager` to the end. Keep it secret: anyone who has
the address can send to your phone.

Alertmanager:

```yaml
receivers:
  - name: anypush
    webhook_configs:
      - url_file: /etc/alertmanager/anypush-url   # contains https://anypush.app/h/YOUR_CHANNEL_TOKEN/alertmanager
        send_resolved: true
```

Grafana: **Alerting → Contact points → Add contact point**, integration **Webhook**, URL
`https://anypush.app/h/YOUR_CHANNEL_TOKEN/alertmanager`.

Each alert group becomes one message: critical alerts are sent at high priority and resolved ones at low priority,
with a link back to the source. This also works from Grafana Cloud.

### 60 seconds: the bridge

**Docker**

```sh
docker volume create anypush-alertmanager
docker run --rm -v anypush-alertmanager:/var/lib/anypush-alertmanager ghcr.io/anypush/anypush-alertmanager init
docker run -d --name anypush-alertmanager --restart unless-stopped -p 9097:9097 \
  -v anypush-alertmanager:/var/lib/anypush-alertmanager ghcr.io/anypush/anypush-alertmanager
docker logs -f anypush-alertmanager
```

The log shows a QR code and a short code. In the anypush app, tap **Connect an agent** and scan it, or type the
code, then approve. A "Connected" message on your phone confirms the connection.

`init` writes a webhook token and prints the Alertmanager receiver and route, and the Grafana contact point,
ready to paste. Copy the token out for Alertmanager:

```sh
docker cp anypush-alertmanager:/var/lib/anypush-alertmanager/webhook-token ./webhook-token
```

**Kubernetes (Helm)**

```sh
helm install anypush-alertmanager oci://ghcr.io/anypush/charts/anypush-alertmanager -n monitoring
kubectl -n monitoring logs -f statefulset/anypush-alertmanager    # scan the code
```

With the Prometheus Operator, `--set alertmanagerConfig.enabled=true` creates the `AlertmanagerConfig` for you.
Read [the namespace note](#kube-prometheus-stack-nothing-arrives) first.

**A binary, with systemd**

Download a release for your platform from
[Releases](https://github.com/anypush/anypush-alertmanager/releases), check it against `checksums.txt`, then:

```sh
sudo install anypush-alertmanager /usr/local/bin/
sudo cp deploy/systemd/anypush-alertmanager.service /etc/systemd/system/
sudo systemctl enable --now anypush-alertmanager
journalctl -u anypush-alertmanager -f                               # scan the code
```

**Try the whole stack.** [`examples/compose`](examples/compose) runs Prometheus, Alertmanager, Grafana with the
dashboard, a demo service whose latency you control, and the bridge, all on one machine:

```sh
cd examples/compose && ./setup.sh && docker compose up -d && docker compose logs -f anypush
./slow.sh 2.4     # the HighLatency alert fires in about a minute
```

## Alertmanager

`init` prints this, with your address and token file filled in:

```yaml
route:
  routes:
    - matchers: [alertname="Watchdog"]
      receiver: anypush
      group_wait: 0s
      group_interval: 1m
      repeat_interval: 1m
      continue: true
    - receiver: anypush
      group_by: [alertname, service]
      repeat_interval: 1h
      continue: true

receivers:
  - name: anypush
    webhook_configs:
      - url: http://anypush-alertmanager:9097/webhook
        send_resolved: true
        max_alerts: 20
        http_config:
          authorization:
            credentials_file: /etc/alertmanager/webhook-token
```

- **`group_by` decides what one Ack silences.** The bridge silences a group by its group labels, and it never
  makes a silence that could match every alert. With `group_by: []`, it silences each alert by its full label
  set, up to 10.
- `repeat_interval` sets how often an unanswered alert comes back as a new question.
- `continue: true` keeps your other receivers working.
- Put the two routes first under your root route.

## Grafana

Grafana has no plugin type for contact points, so the bridge takes Grafana's webhook:

1. **Alerting → Contact points → Add contact point**, integration **Webhook**.
2. URL `http://<bridge>:9097/webhook`, Authorization header scheme `Bearer`, credentials: the webhook token.
3. Optional: under **HMAC signature**, set a secret and give the bridge the same one in
   `ANYPUSH_WEBHOOK_HMAC_SECRET_FILE`.
4. Add the contact point to a notification policy.
5. To try it, fire a real rule (or run `anypush-alertmanager test`): Grafana 13 has no contact-point test button
   for webhooks any more. A group that was open when you changed the policy may stay until it resolves.

To let Ack silence Grafana-managed alerts, and to fetch panel images, give the bridge a service-account token with
the Editor role (it needs to read and write silences, and to render panels):

```sh
ANYPUSH_GRAFANA_URL=https://grafana.example.com
ANYPUSH_GRAFANA_TOKEN_FILE=/run/secrets/grafana-token
```

If a silence API does not answer when someone taps Ack, that Ack only stops the questions for the group (as in
`ack.mode: local`) and the confirmation says so; the next Ack tries the API again. `doctor` says which API
does not answer and why.

Panel images need Grafana's image renderer service. Without it, alerts arrive without a picture.

![Three Grafana 13 screens: the webhook contact point pointing at the bridge, the notification policy that uses it, and an alert rule.](docs/img/grafana-setup.png)

## What happens on the phone

| Alert | On the phone |
|---|---|
| `critical` | A question with Ack and Snooze 1h (and a reply field when an agent hook is set). It rings once per group when you allow high priority for the bridge in the app. |
| `warning` | A question with Ack and Snooze 1h (and a reply field when an agent hook is set). |
| Other severities | A quiet notification without buttons. |
| Resolved | The question is taken back, and a quiet "Resolved after 12 min" arrives. |
| More than 20 open | Further groups go into one summary, updated at most every 5 minutes. |

**Ack** means "I am on it". The bridge makes a 15-minute silence and extends it while the alert fires, for up to 8
hours. If the bridge stops, the silence runs out within 15 minutes and alerts flow again. When the alert
resolves, the silence is removed and the phone says so.

**Snooze 1h** makes one fixed silence that nothing extends.

Change the answers, the severities that ring and more with `profiles` (see [Settings](#settings)).

## Hand an alert to your agent

Set a hook, and a typed reply goes to your agent along with the alert:

```sh
ANYPUSH_AGENT_COMMAND='["/usr/local/bin/my-agent"]'     # runs without a shell: JSON on stdin, the answer on stdout
# or
ANYPUSH_AGENT_URL=https://agent.internal/alert           # a signed webhook (Standard Webhooks)
ANYPUSH_AGENT_SECRET_FILE=/run/secrets/agent-secret
```

A command gets a small environment: `PATH`, `HOME`, `USER`, `LANG`, `TZ`, `TMPDIR`, `XDG_RUNTIME_DIR`,
`DBUS_SESSION_BUS_ADDRESS`, `ANYPUSH_ASK_ID`, and the names you list in `ANYPUSH_AGENT_ENV`. The bridge's own
settings (`ANYPUSH_*`) and secrets never reach it. It runs as the bridge's user, so it can read the state
directory, which holds the bridge's anypush token: for an agent that acts on what alerts say, run it as another
user (for example `["sudo", "-u", "agent", "/usr/local/bin/my-agent"]`) or behind the webhook hook.

- The agent's answer comes back to the phone.
- To ask before it acts, the agent answers
  `{"message": "...", "ask": {"question": "Restart api?", "choices": ["Restart", "Leave it"]}}`. That question is
  answered in the app with the phone unlocked, and the answer comes back to the hook.
- [`examples/agents`](examples/agents) has a script for a headless coding agent and an n8n workflow.
- **The alert is data, not instructions.** Labels and annotations can contain any text. The request says so, and
  the person's words are its only instruction. Give the agent the least privilege it needs.

## Watchdog: know when alerting itself is down

1. In the app, make a plain channel and set **expect a message every** to 5 minutes. That interval is how late
   the phone can learn that alerting is down. This channel comes on top of the bridge, so it needs Plus: the Free
   plan holds one channel or one agent, and the bridge is that one.
2. Give the bridge its address:

   ```sh
   ANYPUSH_WATCHDOG_URL_FILE=/run/secrets/watchdog-url    # contains https://anypush.app/h/YOUR_CHANNEL_TOKEN
   ```

3. Route `Watchdog` to the bridge with `repeat_interval: 1m`. `init` already does this.

Each Watchdog alert makes the bridge send a silent heartbeat: no notification, and it does not count against your
limits. If the heartbeats stop, the channel tells you. If the bridge loses its anypush connection, it also says
so on this channel, because the channel needs no sign-in.

Without the bridge, Alertmanager can send the heartbeat itself: route Watchdog to a webhook receiver whose
`url_file` contains `https://anypush.app/h/YOUR_CHANNEL_TOKEN/0`.

## kube-prometheus-stack: nothing arrives

The Prometheus Operator adds `namespace="<the AlertmanagerConfig's namespace>"` to every route of an
`AlertmanagerConfig`. Alerts from other namespaces, and alerts with no namespace such as `Watchdog`, never reach
the bridge. Pick one of these:

- Set `alertmanager.alertmanagerSpec.alertmanagerConfigMatcherStrategy.type: None` in kube-prometheus-stack's
  values.
- Install the chart in Alertmanager's namespace and use `type: OnNamespaceExceptForAlertmanagerNamespace`.
- Add the receiver to the main Alertmanager config instead, with `alertmanager.config` in kube-prometheus-stack.

kube-prometheus-stack sends Watchdog to the `null` receiver every 12 hours by default. The heartbeat needs it
every minute: add the Watchdog route above.

`anypush-alertmanager doctor` checks every hop and says how to fix what fails.

## Commands

| Command | What it does |
|---|---|
| `serve` | Runs the bridge (the default). When it is not connected, it shows the code to scan. |
| `login` | Connects to anypush: scan the QR code, or type the code in the app. |
| `init` | Writes the webhook token and prints the Alertmanager and Grafana settings. |
| `doctor` | Checks anypush, the clock, Alertmanager or Grafana and the right to silence, Prometheus, the state directory and the watchdog. |
| `test` | Sends a sample alert with a chart. The answer is a dry run that prints the silence it would make. |
| `status` | Shows the connection and the open alerts. |
| `logout` | Ends the connection. Disconnecting the bridge in the app does the same. |

While a bridge is connected, anypush refuses a second approval for it. To move a bridge to
another phone or account, run `logout` (or disconnect it in the app) and log in again. A login after a lost
connection lands on the same agent in the app; questions asked before it are asked again at the alert's next repeat.

## Settings

Environment variables are enough. A YAML file (`-config` or `ANYPUSH_CONFIG`) uses the same names in lower case,
and the environment wins over it. Unknown keys are an error. Every secret also has a `_FILE` form.

| Variable | Default | |
|---|---|---|
| `ANYPUSH_LISTEN` | `127.0.0.1:9097` (image: `0.0.0.0:9097`) | The webhook, `/metrics`, `/healthz`, `/readyz`. Beyond loopback, a token, basic auth or HMAC is required. |
| `ANYPUSH_STATE_DIR` | `~/.local/state/anypush-alertmanager` | The connection and open alerts. Keep it on a volume. |
| `ANYPUSH_WEBHOOK_TOKEN_FILE` | `<state>/webhook-token` | Bearer token for the webhook. |
| `ANYPUSH_WEBHOOK_USERNAME`, `_PASSWORD_FILE` | | Basic auth instead. |
| `ANYPUSH_WEBHOOK_HMAC_SECRET_FILE` | | Grafana's HMAC signature. `_HMAC_TIMESTAMP_HEADER` if you set one in Grafana. |
| `ANYPUSH_WEBHOOK_TLS_CERT`, `_TLS_KEY` | | Serve the webhook over HTTPS. |
| `ANYPUSH_ALERTMANAGER_URL` | the webhook's `externalURL` | For silences. `_USERNAME`, `_PASSWORD_FILE` if it needs them; with those, the URL is required, because credentials never go to an address a webhook names. |
| `ANYPUSH_GRAFANA_URL`, `_TOKEN_FILE` | | Grafana silences and panel images. The address the bridge reaches Grafana at; links on Grafana's `root_url` are fetched there. The token needs the URL: it is never sent to an address a webhook names. |
| `ANYPUSH_PROMETHEUS_URL` | | Draws a chart for each alert. |
| `ANYPUSH_ACK_MODE` | `auto` | `silence`, `local` (only stops asking; no API needed), or `auto`. |
| `ANYPUSH_ACK_SLICE`, `_ACK_MAX` | `15m`, `8h` | How long each Ack silence lasts, and how long it may be extended. |
| `ANYPUSH_CHOICES` | `Ack,Snooze 1h` | Up to 8. More than two are answered in the app. |
| `ANYPUSH_RING_CRITICAL` | `true` | |
| `ANYPUSH_STORM_CAP` | `20` | Open questions before alerts go into one summary. |
| `ANYPUSH_WATCHDOG_URL_FILE` | | A plain channel's address. |
| `ANYPUSH_AGENT_URL` or `_AGENT_COMMAND` | | The agent hook. `_AGENT_TIMEOUT` (10m, at most 15m), `_AGENT_ENV` (names passed on to a command), `_AGENT_FOLLOWUP_SENSITIVE` (true), `_AGENT_FOLLOWUP_LIMIT` (3). |
| `ANYPUSH_NAME` | `Alertmanager (<host>)`, or `Grafana (<host>)` when `ANYPUSH_GRAFANA_URL` is set; the host is left out when it is a container ID | The name shown in the app. A name with the word Alertmanager or Prometheus shows the Prometheus logo beside it, one with Grafana the Grafana logo (in app updates from 2026-12-15; an older app shows the first letter). anypush refuses names that could pass for its own (with words such as admin, support or official); the bridge then uses `Alertmanager` or `Grafana`. |
| `ANYPUSH_LOG_LEVEL`, `_LOG_FORMAT` | `info`, `json` | |

Profiles (YAML only) change the answers, ringing, `sensitive`, or turn questions into plain notifications (`notify: true`) for alerts that match labels:

```yaml
profiles:
  - match: {team: payments}
    choices: [Ack, Snooze 4h]
    ring: true
```

## Monitoring the bridge

- `/metrics` covers time to acknowledge (a histogram), answers by action, open questions, silences kept, relay
  errors, the connection, the inbox and the last webhook.
- [`deploy/grafana/dashboard.json`](deploy/grafana/dashboard.json) is the "anypush on-call" dashboard: time to
  acknowledge, how alert groups ended, and the bridge's health.
- [`deploy/prometheus/rules.yml`](deploy/prometheus/rules.yml) alerts on the bridge itself. Route those alerts to
  another receiver, not only to the bridge.

## Limits

- **Ack is a silence**, and a silence quiets the group for every receiver, not only for your phone.
- Ringing happens at most 3 times an hour per agent, and only when you allow high priority for the bridge in the
  app. New agents follow quiet hours: turn that off for the bridge if critical alerts must come through at night.
- Each agent has a daily limit, which you can change in the app. The Free plan holds one channel or one connected
  agent, counted together. The bridge fits on its own; the watchdog channel or a second agent needs Plus.
- Android shows two answers beside Reply in the notification. More answers are picked in the app. On an iPhone,
  tapping the notification opens the app.
- Everyone you share the bridge with can Ack and instruct the agent. The names shown are display names that
  people chose.
- Run one replica per connection. The state directory is locked to one process, and the watchdog is what watches
  the bridge.
- A sender outside your network, such as Grafana Cloud, must reach the bridge over HTTPS, or use a channel address
  for notifications only.
- This is not a paging product: there are no schedules or escalation tiers.

## Security

The bridge stores its connection in a 0700 directory with files at mode 0600. It never logs a token or a channel
address, and it fetches images only from your Grafana and Prometheus. See [SECURITY.md](SECURITY.md) to report a
problem, and [DESIGN.md](DESIGN.md) for how it works.

## License

MIT. This project is not affiliated with or endorsed by Grafana Labs or the Prometheus project. Prometheus and
Alertmanager are projects of the Cloud Native Computing Foundation. Grafana is a trademark of Grafana Labs.
