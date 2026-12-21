#!/usr/bin/env bash
set -euo pipefail

install() {
  mkdir -p /cnab/app/outputs
  printf '%s' "$CONNSTR" > /cnab/app/outputs/received
}

# Call the requested function and pass the arguments as-is
"$@"
