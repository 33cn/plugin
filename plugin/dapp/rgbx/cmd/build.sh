#!/bin/bash
# 官方ci集成脚本
set -e
set -o pipefail

strpwd=$(pwd)
strcmd=${strpwd##*dapp/}
strapp=${strcmd%/cmd*}

OUT_DIR="${1}/$strapp"
#FLAG=$2

mkdir -p "${OUT_DIR}"
cp -r ./ci/* "${OUT_DIR}"

CHAIN33_PATH=$(go list -f "{{.Dir}}" github.com/33cn/chain33)
PLUGIN_PATH=$(go list -f "{{.Dir}}" github.com/33cn/plugin)

# copy base configs for ci compose
# The module cache marks this template read-only (0444). cp keeps the destination mode, so a
# rebuild would otherwise fail with "Permission denied" copying over the previous copy.
cp "${CHAIN33_PATH}/cmd/chain33/chain33.test.toml" "${OUT_DIR}"
chmod u+w "${OUT_DIR}/chain33.test.toml"
cp "${PLUGIN_PATH}/chain33.para.toml" "${OUT_DIR}"
# Canonical RgbxToken artifacts live in plugin/dapp/evm/contracts/rgbx; stage them for the E2E harness.
cp "${PLUGIN_PATH}/plugin/dapp/evm/contracts/rgbx/RgbxToken.abi" "${OUT_DIR}/RgbxToken.abi"
cp "${PLUGIN_PATH}/plugin/dapp/evm/contracts/rgbx/RgbxToken.bin" "${OUT_DIR}/RgbxToken.bin"
