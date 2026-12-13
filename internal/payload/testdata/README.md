`alertmanager.json` and `grafana.json` follow the documented shapes (Alertmanager webhook version 4, Grafana
webhook version 1). They carry what a recording may not: truncated alerts, two alerts in one group.

The others were recorded in the rehearsal of 2026-12-13 from the example stack (`examples/compose`), through a
capture receiver beside the bridge's, and are kept as sent apart from the redaction noted here:

- `grafana-13.3.3-firing.json`, `grafana-13.3.3-resolved.json`: Grafana 13.3.3, a Grafana-managed rule on the
  demo's latency metric, webhook contact point. Nothing redacted: every address is the stack's own localhost.
- `alertmanager-0.35.1-firing.json`, `alertmanager-0.35.1-resolved.json`: Prometheus Alertmanager v0.35.1, webhook
  version 4, the demo's `HighLatency` rule as Prometheus sent it, passed through a second Alertmanager to the capture
  receiver. Nothing redacted: the host names are the stack's container IDs.
