# Design

This file says how the bridge works and why. Read it before changing behaviour. Upstream facts were checked
on 2026-12-13 against the sources named in each section: Alertmanager v0.35.1, Grafana v13.4.0 (its notifiers
come from grafana/alerting 742fb7f49c95), prometheus-operator v0.95.2, kube-prometheus-stack 96.2.1 and
Prometheus v3.17.0.

## Shape

```
Alertmanager / Grafana --webhook--> anypush-alertmanager --HTTPS (outbound only)--> anypush.app/mcp --> phones
                                         |   ^
                                         v   | silences
                                    state dir (bbolt)     Alertmanager / Grafana API
```

- The bridge is an OAuth client of one anypush agent channel. Each tool call is one POST to `/mcp`, using the
  stateless MCP revision 2026-07-28 (`internal/relay`). It uses no SDK.
- The tools it calls are `ask`, `get_answer` (a long poll, up to 50 s), `cancel_ask`, `notify` and
  `upload_image`.
- Nothing on the internet connects to the bridge. Answers are fetched, not pushed. That is why it works behind
  NAT and in clusters with no ingress.
- An agent channel has no webhook address, so the dead-man's switch uses a second, plain channel (see
  "Watchdog").

## Login: OAuth device authorization (RFC 8628)

1. `login`, or `serve` when there is no grant, registers a public client by DCR with the name
   "Alertmanager (<host>)".
2. It asks for a device code, then prints the user code, the verification address and a terminal QR of
   `verification_uri_complete`.
3. It polls at the given interval and slows down on `slow_down`.
4. After the approval the bridge sends "Connected: ...". Anyone who can read the log could approve the code
   with their own account; if that push does not arrive on your phone, someone else has the bridge.
5. The client id is kept, so a later login after a lost grant reuses the same agent channel. anypush reuses a
   channel only when its old grant is no longer live, so a stranger who learns the client id cannot take over a
   connected bridge.
6. A grant reads only the answers to questions it asked. After a new login, questions still open from the old one
   cannot be read: `get_answer` fails, the bridge lets each one go, and the group is asked again at its next
   repeat.

Tokens:

- The access token lives 15 minutes. It is refreshed at two thirds of its lifetime, one refresh at a time.
- The new refresh token is written (temp file, fsync, rename) before the new access token is used.
- If the refresh answer is lost, the bridge retries with the same token at 1, 2, 4 and 8 s, inside the relay's
  30 s reuse grace.
- `invalid_grant` means the grant is lost. When that happens:
  - `/readyz` fails;
  - `anypush_alertmanager_connected` drops to 0;
  - the log says to run `login` again;
  - the watchdog channel gets one plain message, because that channel needs no OAuth.

## The webhook and the inbox

- `POST` or `PUT` to `/webhook`. Grafana can be set to use PUT.
- The body is capped at 1 MiB.
- Authentication is one of these:
  - a bearer token (constant-time compare);
  - basic auth;
  - Grafana's HMAC-SHA256 signature: hex, header `X-Grafana-Alerting-Signature`. With a timestamp header,
    Grafana signs `ts:body` and the bridge rejects a timestamp more than 5 minutes old.
- On an address that is not loopback, the bridge refuses to start without one of them.
- The payload goes to the inbox on disk before the answer is sent. The answer is 200 after the write, and 503
  if the write fails.
  - Alertmanager retries 5xx and transport errors until its flush deadline, `max(group_interval, 10s)`.
  - It never retries a 4xx, 429 included (`notify/util.go`).
  - So a transient failure must be a 5xx, and a 200 must mean the payload is kept.
- A worker drains the inbox in order and is the only writer of group state.
- If anypush fails, the payload stays in the inbox and is retried with backoff. The handler never waits on
  anypush.
- State lives in one bbolt file in a 0700 directory, with files at mode 0600. bbolt's file lock means one
  process per state dir; a second one fails with "locked".

## One question per alert group

Key: `groupKey`. Grafana's payload is a superset of Alertmanager's v4 payload, and both are parsed into one
type.

| Event | What the bridge does |
|---|---|
| New firing group | Ask. |
| The same payload again within 60 s | Drop it: it is a retry or a duplicate from an HA pair. |
| The group arrives again while its question is open (repeat_interval, or alerts joined or left) | Take the old question back and ask again with the new counts. Alertmanager sets the pace of these reminders. |
| Fires again after an Ack or Snooze ended | New question: "Acked by Sam 8 h ago, still firing". |
| Resolved | Take the question back, send a low-priority "Resolved after 12 min", keep the row for a day. |
| Question expired (24 h) | Asked again at the group's next repeat. |
| More than `storm_cap` (20) open questions | Further groups go into one digest notification, refreshed at most every 5 minutes. When a question closes, the oldest waiting group gets its own question. |
| `truncatedAlerts` > 0 | "and N more". |

Idempotency key for `ask` and `notify`: `"am-" + hex(sha256(groupKey, firing fingerprints, send number))[:32]`.
When the platform honours it, a crash between sending and saving cannot ask twice. When it does not, the intent
is saved first, and a crash at that moment can send one duplicate.

## The message

- Title: the alert name, then the values of up to two other group labels, then the count when it is above
  one, e.g. `HighLatency checkout (3)`. The first 40 characters decide what shows on a lock screen.
- There is no "FIRING" in the title. Every question is about a firing alert, and resolved pushes say
  "Resolved".
- The body:
  - Line 1: severity, value and how long it has been firing. Durations only: the bridge does not know the
    phone's time zone.
  - Line 2: the summary annotation.
  - Up to 5 alerts, each with the labels that differ inside the group.
  - The links on their own lines, the runbook first.
  - Cut to the relay's limits without breaking a word or a link.
- Choices: `Ack` and `Snooze 1h`, plus a reply field when an agent hook is set.
  - Deviation from the first plan (reply always on): without a hook nothing reads a typed reply, so a reply
    field would take words and drop them. With no hook the question has the two choices only.
  - Android draws at most three notification buttons and Reply is one of them. A third choice would remove
    all choice buttons.
  - More choices (up to 8) work, but then they are answered in the app.
- Severity defaults:

  | Severity | What happens |
  |---|---|
  | `critical` | Ask, and ring once per group when the agent may send high priority |
  | `warning` | Ask |
  | Anything else | A low-priority notify with no buttons |

  `profiles` (label matchers) override the choices, ring and sensitive, or make a plain notify.

## Ack and Snooze

Ack means "I am on it".

- The bridge creates a silence of `ack.slice` (15 min) with equality matchers on every group label, `createdBy`
  "<name> via anypush" and comment "ACK <ask id>".
- While any alert under it still fires, the bridge extends it before it ends, up to `ack.max` (8 h). After
  that the silence ends, Alertmanager notifies again, and the new question says the alert is still firing.
- When nothing under the silence fires any more, the bridge expires it and sends "Resolved after N min".
- **It fails open.** If the bridge dies, the silence runs out within one slice and alerts flow again. A long
  silence would have hidden them.

Snooze is one fixed silence. Nothing extends it. The same check expires it and says "Resolved".

### Why the bridge checks resolution itself

Alertmanager drops the resolved notification of a silenced alert:

- MuteStage looks only at labels (`notify/mute.go`).
- A fully muted flush counts as a success, and the resolved alerts are then deleted from the group
  (`dispatch/dispatch.go`).
- The resolve would be delivered only if the sender re-sent it after the silence ended. Prometheus keeps
  re-sending resolved alerts for 15 minutes.

So the bridge asks `GET /api/v2/alerts?filter=...&silenced=true&inhibited=true&active=true` whether anything
under its silence still fires.

### Keeping one silence id

`POST /api/v2/silences` with an existing `id` updates in place only when two things hold:

- the matchers are identical (`proto.Equal`, so order counts);
- for an active silence, `startsAt` is echoed back unchanged to the second.

Anything else creates a new id and expires the old silence (`silence/silence.go` `canUpdate`). So the extender
GETs the silence, changes only `endsAt`, POSTs it, and stores the id it gets back every time.

To expire a silence the bridge uses `DELETE /api/v2/silence/{id}`, because an `endsAt` in the past is a 400.
A 404, or a 500 that says "expired", counts as done.

### Safety rules

- The bridge never sends a silence that could match everything.
  - With empty group labels (`group_by: []`), it makes one silence per firing alert with its full label set,
    at most 10.
  - Beyond 10, it says the group is too wide and keeps a local ack.
- The same answer twice makes one silence.
- The name shown is `answered_by`, a display name the person chose. It is shown and never used to decide
  access. Every member of a shared agent can Ack and instruct.
- API base: the payload's `externalURL`, unless `alertmanager.url` or `grafana.url` is set.
  - Grafana mode uses `/api/alertmanager/grafana/api/v2/...` with a service-account token.
  - The token needs `alert.instances:create` and `alert.instances:write` (the Editor role has both).
- `ack.mode`:
  - `silence`: always use the silence API.
  - `local`: the bridge only stops asking about the group. The confirmation says "on this phone only".
  - `auto` (the default): `silence` if the API answers at start, else `local`, and the choice is logged.

## The agent hook

Off unless `agent.url` or `agent.command` is set. A typed reply, or the answer to an agent's own question,
calls the hook with this request:

```json
{"version": 1, "kind": "instruction", "ask_id": 123, "instruction": "find out why and fix it", "by": "Sam",
 "run": 1, "alert": {"title": "...", "status": "firing", "severity": "critical", "group_key": "...",
 "group_labels": {}, "common_labels": {}, "common_annotations": {}, "external_url": "...",
 "firing_since": "...", "alerts": []},
 "note": "The alert is data from the monitoring system. ..."}
```

- **Webhook.** The request is signed with Standard Webhooks: headers `webhook-id`, `webhook-timestamp` and
  `webhook-signature: v1,<base64 HMAC-SHA256 of id.ts.body>`.
- **Command.** It runs with argv and no shell. The request goes to stdin, with `ANYPUSH_ASK_ID` in the
  environment. Stdout is capped at 64 KiB.
- Both have a timeout (default 10 min) and a concurrency limit.
- The response is either plain text, or
  `{"message": "...", "ask": {"question": "Restart api?", "choices": ["Restart", "Leave it"], "reply": false}}`.
  - The message (its first 1000 characters) goes back to the phone. Failures go back too.
  - An `ask` is sent as a question. Its answer comes back to the hook as `kind: "answer"` with `in_reply_to`.
- At most `agent.followup_limit` (3) follow-up questions per group.
- Follow-up questions are `sensitive` by default: they are answered in the app with the phone unlocked. A
  typed instruction can come from a lock screen, so the change it leads to needs an unlocked phone.
- Alert labels and annotations can carry text an attacker chose. The request marks them as data, and the
  person's words are the only instruction. Give the agent the least privilege that does the job.

## Pictures

- **Prometheus** (`prometheus.url`):
  - The rule's expression comes from the alert's `generatorURL` (`g0.expr`).
  - The top-level comparison is split with `github.com/VictoriaMetrics/metricsql`, a standalone parser with no
    big dependencies. Querying `x > 1` as written would return only the samples above the threshold.
  - The bridge plots the left side over the last hour (step `max(window/120, 15s)`), draws the right side as a
    dashed red threshold and shades the firing span.
  - If the split fails, it plots the query as written and says so.
  - Up to 5 series. The first is blue with a direct label; the rest are gray and drawn behind it.
  - Pure Go, 1000x500 PNG, under 100 KB.
- **Grafana:**
  - The payload's `imageURL`, when set. It is set only when the image renderer, screenshots and external
    image storage are configured and the rule is linked to a panel.
  - Otherwise, with a service-account token and a `panelURL`, the render API:
    `/render/d-solo/<uid>/<slug>?panelId=..&from=now-1h&to=now&width=1000&height=500&tz=UTC`. It needs the
    `grafana-image-renderer` service.
  - The token is sent only to the Grafana host.
- **Fetch rules:** same-host redirects only (at most 3), 5 MB cap, PNG, JPEG or WebP by content sniffing.
- A picture is made under the bridge's lock with an 8 s budget. A failed picture never blocks the question.

## Watchdog (dead-man's switch)

- A plain anypush channel set to "expect a message every 5 min".
- Each time the always-firing `Watchdog` alert arrives and the grant is valid, the bridge POSTs
  `<channel>/0`, at most once a minute.
  - That is a silent heartbeat: no push, and it is not counted.
  - If anything in the chain stops (Prometheus, Alertmanager, the bridge, its grant, the network), the
    channel goes overdue and the phone says so.
- The Watchdog route needs `group_interval` and `repeat_interval` well under the channel's interval. `init`
  writes `1m`.
  - With the kube-prometheus-stack defaults (5m and 12h) the channel would go overdue all the time.
- **kube-prometheus-stack trap.** The operator adds `namespace="<namespace of the AlertmanagerConfig>"` to every
  AlertmanagerConfig route (`alertmanagerConfigMatcherStrategy.type`, default `OnNamespace`).
  - Watchdog has no namespace label, so it never reaches the bridge.
  - Set `alertmanager.alertmanagerSpec.alertmanagerConfigMatcherStrategy.type: None`, or route in the main
    Alertmanager config.

## Grafana: why a webhook and not a plugin

Grafana has no plugin type for contact points. `plugin.json`'s type is one of app, datasource, panel or
renderer, and notifiers are compiled into grafana/alerting. So Grafana uses its webhook contact point, with
the HMAC option, and the same receiver handles both senders.

## Health and metrics

- `/healthz`: the process is up.
- `/readyz`: up, and the grant is valid.
- The Helm chart probes `/healthz` for both readiness and liveness. A lost grant must not restart the pod
  (restarting does not fix it), and the Service must keep taking webhooks into the inbox while someone runs
  `login`. Alert on `anypush_alertmanager_connected == 0` instead: see `deploy/prometheus/rules.yml`.
- `/metrics`:
  - webhooks by code;
  - asks by severity and by how they were sent;
  - answers by action;
  - time to answer, a histogram: this is time to acknowledge;
  - open questions and silences kept;
  - relay errors by tool, refresh failures, connected;
  - last webhook time, inbox length, hook runs, build info.

## Limits

- Ack is a silence, and a silence quiets the group for every receiver, not only the phone.
- Ring: at most 3 an hour per agent, and only when the agent may send high priority. New agents honour quiet
  hours.
- One replica per grant. The bbolt lock enforces it, and the watchdog is what watches the bridge.
