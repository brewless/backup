#!/usr/bin/env bash
# Reproducible release binaries: same commit and Go version → same bytes.
# Usage: scripts/build.sh OUTDIR VERSION COMMIT
set -euo pipefail
out="$1"; version="$2"; commit="$3"
mkdir -p "$out"
export CGO_ENABLED=0 GOFLAGS="-trimpath -buildvcs=false -mod=readonly"
for os in linux darwin; do
  for arch in amd64 arm64; do
    GOOS=$os GOARCH=$arch go build \
      -ldflags "-s -w -buildid= -X github.com/brewless/backup/internal/version.Version=${version} -X github.com/brewless/backup/internal/version.Commit=${commit}" \
      -o "$out/brewless-backup_${version}_${os}_${arch}" ./cmd/brewless-backup
  done
done
ls -l "$out"
