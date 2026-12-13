#!/bin/sh
# Makes the webhook token both Alertmanager and the bridge read. Run once before docker compose up.
set -eu
cd "$(dirname "$0")"
mkdir -p secrets
[ -s secrets/webhook-token ] || head -c 32 /dev/urandom | base64 | tr -d '/+=\n' > secrets/webhook-token
chmod 644 secrets/webhook-token   # the containers run as other users; keep this directory to yourself
echo "token in $(pwd)/secrets/webhook-token"
