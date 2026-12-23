#!/bin/bash
# shellcheck disable=SC2207
set +e

OP="${1}"
path="${2}"
CONFIG_FILE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/.golangci.yml"

function filterLinter() {
    # 不用 res=$(...) 捕获后判断长度：那样只收 stdout，golangci-lint 自身的报错走 stderr
    # 会被丢弃，配置错误时会伪装成"检查通过"。这里直接用退出码。
    golangci-lint run --config "${CONFIG_FILE}" --issues-exit-code=1 --timeout=20m --show-stats=false ./...
}

function testLinter() {
    cd "${path}" >/dev/null || exit
    golangci-lint run --config "${CONFIG_FILE}" --issues-exit-code=1 --timeout=20m --show-stats=false --enable=nolintlint ./...

    cd - >/dev/null || exit
}

function main() {
    if [ "${OP}" == "filter" ]; then
        filterLinter
    elif [ "${OP}" == "test" ]; then
        testLinter
    fi
}

# run script
main
