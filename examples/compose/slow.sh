#!/bin/sh
# Sets the demo checkout's p99 latency in seconds, stepping there over 30 seconds so the chart shows a ramp.
set -eu
to=${1:?usage: ./slow.sh SECONDS   (for example 2.4 to fire the alert, 0.3 to resolve it)}
dir=$(dirname "$0")/demo
from=$(awk '/^checkout_latency_p99_seconds/ {print $2}' "$dir/metrics")
for i in 1 2 3 4 5 6; do
  v=$(awk -v a="$from" -v b="$to" -v i="$i" 'BEGIN {printf "%.2f", a + (b - a) * i / 6}')
  printf '# HELP checkout_latency_p99_seconds p99 latency of checkout requests.\n# TYPE checkout_latency_p99_seconds gauge\ncheckout_latency_p99_seconds %s\n' "$v" > "$dir/metrics.tmp"
  mv "$dir/metrics.tmp" "$dir/metrics"
  [ "$i" = 6 ] || sleep 5
done
echo "checkout p99 is now ${to}s"
