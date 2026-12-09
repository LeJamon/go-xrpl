#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

./scripts/require-native.sh

build_version="${VERSION:-$(git describe --tags --always --dirty)}"
if [[ "$build_version" =~ [[:space:]] ]]; then
    echo "VERSION must not contain whitespace" >&2
    exit 2
fi

tags="${GOXRPL_BUILD_TAGS:-}"

mkdir -p ../tmp
go build -v \
    ${tags:+-tags "$tags"} \
    -ldflags="-X=github.com/LeJamon/go-xrpl/version.Version=${build_version}" \
    -o ../tmp/goxrpl ./cmd/goxrpl

if [[ ",${tags}," == *,mptcrypto,* ]]; then
    ../tmp/goxrpl version | grep -Fx "Confidential MPT crypto: available" >/dev/null || {
        echo "mptcrypto build did not link the native backend" >&2
        exit 1
    }
else
    echo "note: built without the mptcrypto tag; ConfidentialTransfer is reported unsupported (use 'just build-mpt')" >&2
fi
