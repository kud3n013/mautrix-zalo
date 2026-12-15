#!/bin/sh
# Container entrypoint for a self-hosted Zalo bridge on Beeper.
# This script does not register anything and it does not run bbctl.
# bbctl run does not support zalo. Do not use bbctl proxy or --address.
set -eu

DATA_DIR=${MAUTRIX_ZALO_DATA_DIR:-/data}
BINARY=${MAUTRIX_ZALO_BINARY:-/usr/bin/mautrix-zalo}
CONFIG=$DATA_DIR/config.yaml
# UID and GID are image environment variables (see the Dockerfile). This
# entrypoint is /bin/sh, which on Alpine is ash and can read them. Bash would
# shadow UID with the real user id, so do not run this file under bash.
# shellcheck disable=SC3028
run_uid=${UID:-1337}
run_gid=${GID:-$run_uid}

die() {
    echo "mautrix-zalo: $*" >&2
    exit 1
}

if [ ! -f "$CONFIG" ]; then
    cat >&2 <<'EOF'
mautrix-zalo: config.yaml is missing from the data directory.

This image does not register a bridge and it does not run bbctl.
bbctl run does not support zalo. Do not use bbctl proxy or --address.

On the host:

  bbctl login
  bbctl config --type bridgev2 --param pickle_key=PASTE_A_LONG_RANDOM_SECRET --output config.yaml sh-zalo
  python3 scripts/merge_network_config.py config.yaml
  python3 scripts/check_beeper_config.py config.yaml

Mount the checked file at /data/config.yaml (mode 0600) and start again.
The process working directory is /data. file:sh-zalo.db and ./logs/bridge.log
are created there. Beeper dials neither port 4000 nor a public URL.
EOF
    exit 1
fi

if [ -f "$DATA_DIR/registration.yaml" ]; then
    echo "mautrix-zalo: ignoring registration.yaml. Beeper uses the tokens inside config.yaml from bbctl, not a local mautrix-zalo -g file." >&2
fi

grep -q '^[[:space:]]*software: hungry[[:space:]]*$' "$CONFIG" \
    || die "homeserver.software must be hungry. Run scripts/check_beeper_config.py"
grep -q '^[[:space:]]*domain: beeper.local[[:space:]]*$' "$CONFIG" \
    || die "homeserver.domain must be beeper.local"
grep -q '^[[:space:]]*websocket: true[[:space:]]*$' "$CONFIG" \
    || die "homeserver.websocket must be true. Do not use bbctl proxy."
grep -q '^[[:space:]]*address: irrelevant[[:space:]]*$' "$CONFIG" \
    || die "appservice.address must stay irrelevant. Do not pass --address."
grep -q '^network:[[:space:]]*$' "$CONFIG" \
    || die "network: section missing. Run scripts/merge_network_config.py on the host."
grep -q "^[[:space:]]*command_prefix: '!zalo'[[:space:]]*$" "$CONFIG" \
    || die "bridge.command_prefix must be '!zalo'. Run scripts/merge_network_config.py"

if grep -q 'PLACEHOLDER' "$CONFIG"; then
    die "config.yaml still contains PLACEHOLDER. Use the file bbctl wrote, not config/bbctl-bridgev2.example.yaml"
fi

mkdir -p "$DATA_DIR/logs"
if [ "$(id -u)" -eq 0 ]; then
    chown -R "$run_uid:$run_gid" "$DATA_DIR"
    cd "$DATA_DIR"
    exec su-exec "$run_uid:$run_gid" "$BINARY" -c "$CONFIG"
fi
cd "$DATA_DIR"
exec "$BINARY" -c "$CONFIG"
