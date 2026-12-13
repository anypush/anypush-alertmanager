# HighLatency (demo)

The demo checkout service reports a p99 latency above 1 second.

1. Look at the chart in the notification: did it climb slowly or jump?
2. In the demo, the latency is whatever `./slow.sh` last set. `./slow.sh 0.3` brings it back.
3. In a real service: check recent deploys, the database, and upstream dependencies, in that order.
