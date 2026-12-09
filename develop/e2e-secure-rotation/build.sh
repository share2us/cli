#!/bin/bash
# Build the three binaries from THIS checkout (GOWORK=off: the cli-core version in go.mod, not a sibling checkout).
set -e
ROOT=$(cd "$(dirname "$0")/../.." && pwd); OUT=${1:?output dir}; mkdir -p "$OUT"
cd "$ROOT"
export GOWORK=off CGO_ENABLED=0
go build -o "$OUT/s2u" .
go build -tags e2e_staging -o "$OUT/seed" ./develop/e2e-secure-rotation/seed
go build -tags e2e_staging -o "$OUT/apicall" ./develop/e2e-secure-rotation/apicall
echo "export S2U=$OUT/s2u SEED=$OUT/seed APICALL=$OUT/apicall"
