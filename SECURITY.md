# Security

Report a vulnerability to hello@anypush.app (subject "security"), or privately through GitHub's "Report a vulnerability" on this
repository. Please do not open a public issue for it. We answer within three working days.

## What the bridge protects, and how

- **It only calls out.** The bridge connects to anypush.app over HTTPS and polls for answers. Nothing on the
  internet connects to it. The webhook listens on 127.0.0.1 by default; on any other address it refuses to start
  without webhook authentication (a bearer token, basic auth or Grafana's HMAC signature).
- **The anypush connection** is an OAuth grant for one agent channel, approved by you in the app with a code. The
  access token lives 15 minutes; the refresh token is saved (mode 600, in a 700 directory) before it is used.
  `anypush-alertmanager logout` revokes it; so does disconnecting the agent in the app.
- **The login code is in the log** while it waits (5 minutes), so a container's first log can show it. Anyone who
  reads that log in time could approve it with their own account, and your alerts would go to their phone. Keep
  the log private while logging in, and check the push "Connected: Alertmanager (...)" reaches your phone. If it
  does not, run `anypush-alertmanager logout` and log in again.
- **Who can answer.** Everyone you share the bridge's agent with in the app can Ack, Snooze and send instructions.
  The name shown ("Acked by Sam") is the display name the person chose: it is shown, never used to decide access.
- **Ack is a silence**, made with equality matchers on the group's labels. The bridge never makes a silence that
  could match every alert. Silences are short (15 minutes) and extended only while the alert fires, so if the
  bridge stops, they run out and alerts flow again.
- **The agent hook** is off unless you configure it. Alert labels and annotations can contain text an attacker
  chose; the hook receives them as data, delimited, with the person's typed words as the only instruction. Give
  the agent the least privilege it needs. Its follow-up questions need an unlocked phone by default.
- **Pictures** are fetched only from the configured Grafana and Prometheus, at most 5 MB, and only PNG, JPEG or
  WebP. Grafana's token is never sent to another host.
- **Secrets** (the webhook token, the Grafana token, the watchdog channel's address, the hook secret) can be read
  from files, and are never logged.
