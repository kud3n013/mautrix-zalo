#!/bin/sh
# Build mautrix-zalo the same way the other mautrix bridgev2 bridges do.
# bbctl run does not support this bridge and this script does not call bbctl.
set -eu
cd "$(dirname "$0")"
if [ ! -f go.mod ]; then
    echo "go.mod is not in this tree yet, so there is nothing to compile." >&2
    echo "The bridge module is produced with the connector. This script does not fetch one." >&2
    echo "When go.mod is present, the build command is:" >&2
    echo "  BINARY_NAME=mautrix-zalo go tool maubuild" >&2
    exit 1
fi
BINARY_NAME=mautrix-zalo go tool maubuild "$@"
