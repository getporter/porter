#!/usr/bin/env bash
set -euo pipefail

install() {
  mkdir -p /cnab/app/outputs
  printf '10.0.0.1' > /cnab/app/outputs/ip
}

# Call the requested function and pass the arguments as-is
"$@"
