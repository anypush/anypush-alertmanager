# Changelog

## 0.1.2 (2026-12-14)

- With `ANYPUSH_GRAFANA_URL` set, the default name is `Grafana (<host>)` instead of `Alertmanager (<host>)`.
  The anypush app shows the Grafana logo beside a name with the word Grafana, and the Prometheus logo beside one
  with Alertmanager or Prometheus (app updates from 2026-12-15). A name refused by anypush falls back to
  `Grafana` or `Alertmanager` the same way. An existing connection keeps the name it registered with.

## 0.1.1 (2026-12-13)

- Metrics: every series the Grafana dashboard reads now exists at zero from the start. Before, an answer, an
  outcome or a time to acknowledge appeared only when it first happened, so `increase()` did not count the first
  one after a start, and a quiet setup's dashboard showed no acks at all.

## 0.1.0 (2026-12-13)

First release.

- Alerts from Prometheus Alertmanager and Grafana arrive in the anypush app as a question per alert group, with
  Ack and Snooze 1h, and a reply field when an agent hook is set.
- Ack makes a 15-minute silence that the bridge extends while the alert fires (up to 8 hours) and that ends by
  itself if the bridge stops. Snooze makes one fixed silence. `ack.mode: local` works without the silence API; an Ack whose silence cannot be made falls back to it
  for that group alone.
- Resolved alerts take the question back and say how long they fired. A group that fires again starts a new
  episode: a critical one rings again.
- A 1-hour chart of the rule's metric with its threshold (Prometheus), or the panel image (Grafana), also when the
  bridge reaches Grafana at another address than its `root_url`.
- A typed reply goes to an agent hook (a signed webhook or a command), which may ask back before it acts.
- A dead-man's switch through an anypush channel's heartbeat, fed by Alertmanager's Watchdog alert.
- Login with a QR code or a short code (OAuth device authorization). If anypush refuses the host name in the
  client name, the bridge registers as `Alertmanager`. A container ID as host name is left out of the name.
- Every question and notification carries an idempotency key when anypush accepts one, so a crash between
  sending and saving does not ask twice.
- `init`, `doctor`, `test`, `status`, `logout`; `/metrics`, a Grafana dashboard and alert rules for the bridge.
- Docker image, Helm chart (OCI) with an optional AlertmanagerConfig, systemd unit, compose example.
- Credentials (a Grafana token, Alertmanager basic auth) go only to an address set in the configuration, never to
  the `externalURL` a webhook names; setting them without the address is a configuration error.
- An agent command gets a small environment (PATH, HOME, locale and the like, plus the names in
  `ANYPUSH_AGENT_ENV`), never the bridge's own `ANYPUSH_*` settings. `ANYPUSH_AGENT_TIMEOUT` is honored, up to 15 min.
- Only the token endpoint can end the connection: an access token refused twice is retried later, and a refresh
  that has started runs to its end inside the server's grace period.
- The image's state directory belongs to the nonroot user, so a new Docker volume is writable.
