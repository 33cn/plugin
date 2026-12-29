#!/bin/bash
# Compile RgbxToken with the pinned solc and check Bin/ABI/generated/template-hash consistency.
# Used by CI (ci_rgbx) and runnable locally from anywhere: plugin/dapp/evm/contracts/rgbx/check_artifacts.sh
# Reuses an existing solc on NODE_PATH when available; otherwise installs solc@0.8.39 into
# ${RGBX_SOLC_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/rgbx-solc}.
set -euo pipefail

DIR=$(cd "$(dirname "$0")" && pwd)

if [ -z "${NODE_PATH:-}" ] || ! NODE_PATH="${NODE_PATH}" node -e 'require("solc")' >/dev/null 2>&1; then
  solc_dir="${RGBX_SOLC_DIR:-${RUNNER_TEMP:-${TMPDIR:-/tmp}}/rgbx-solc}"
  if [ ! -f "${solc_dir}/node_modules/solc/package.json" ]; then
    npm install --prefix "${solc_dir}" --no-save --no-package-lock solc@0.8.39
  fi
  export NODE_PATH="${solc_dir}/node_modules${NODE_PATH:+:${NODE_PATH}}"
fi
node "${DIR}/check_artifacts.js"
