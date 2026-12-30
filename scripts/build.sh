#!/bin/sh
# Static builds, so the binaries work inside an otherwise empty rootfs.
set -eu
cd "$(dirname "$0")/.."
export CGO_ENABLED=0
mkdir -p build
for c in podruntime modelserver loadgen; do go build -trimpath -o "build/$c" "./cmd/$c"; done
go build -trimpath -o build/probe ./test/probe
# Same runtime without the minimum limits, so the sweep can measure them.
go build -trimpath -tags nofloors -o build/podruntime-nofloors ./cmd/podruntime
go test -c -tags integration -o build/integration.test ./test/integration
