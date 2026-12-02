#!/usr/bin/env bash
# Runs the integration tests against MinIO (Object Lock), PostgreSQL 15–18
# with pgvector and MariaDB 11, in containers on a private network.
# Works with docker or podman: CONTAINER=podman scripts/it.sh
#
#   scripts/it.sh                 all integration tests
#   scripts/it.sh -run TestT13    a selection (go test flags)
#   BB_IT_MEASURE=1 scripts/it.sh -run TestMeasure   the phase 0 measurements
set -euo pipefail
cd "$(dirname "$0")/.."
C="${CONTAINER:-$(command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && echo docker || echo podman)}"
NET=bbit
KEEP="${BB_IT_KEEP:-}"
MINIO_IMAGE="${MINIO_IMAGE:-cgr.dev/chainguard/minio@sha256:3d31f083d667321d205e35b7aa3cb924677b65428b52843d158a38c2a204070a}"
PG_IMAGES="${PG_IMAGES:-15 16 17 18}"
MARIADB_IMAGE="${MARIADB_IMAGE:-docker.io/library/mariadb:11}"

cleanup() {
  if [ -z "$KEEP" ]; then
    $C rm -f bbit-minio bbit-mariadb $(for v in $PG_IMAGES; do echo "bbit-pg$v"; done) >/dev/null 2>&1 || true
    $C network rm $NET >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
cleanup
$C network create $NET >/dev/null

$C run -d --name bbit-minio --network $NET -e MINIO_ROOT_USER=bbit-root -e MINIO_ROOT_PASSWORD=bbit-root-secret-123 \
  "$MINIO_IMAGE" server /data --address :9000 >/dev/null
for v in $PG_IMAGES; do
  $C run -d --name "bbit-pg$v" --network $NET -e POSTGRES_PASSWORD=bbit-pg-pass -e POSTGRES_DB=app \
    "docker.io/pgvector/pgvector:pg$v" -c shared_buffers=64MB -c max_wal_size=2GB >/dev/null
done
$C run -d --name bbit-mariadb --network $NET -e MARIADB_ROOT_PASSWORD=bbit-maria-pass -e MARIADB_DATABASE=app \
  "$MARIADB_IMAGE" >/dev/null

$C build --target it -t brewless-backup-it:local . >/dev/null

PGS=""
for v in $PG_IMAGES; do PGS="$PGS bbit-pg$v:$v"; done
$C run --rm --network $NET \
  --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined \
  -e BB_IT_S3=http://bbit-minio:9000 -e BB_IT_S3_ACCESS=bbit-root -e BB_IT_S3_SECRET=bbit-root-secret-123 \
  -e BB_IT_PG="$PGS" -e BB_IT_PG_PASSWORD=bbit-pg-pass \
  -e BB_IT_MARIADB=bbit-mariadb -e BB_IT_MARIADB_PASSWORD=bbit-maria-pass \
  -e BB_IT_MEASURE="${BB_IT_MEASURE:-}" -e BB_IT_OBJECTS="${BB_IT_OBJECTS:-}" -e BB_IT_DB_MB="${BB_IT_DB_MB:-}" \
  -e BB_IT_RESULTS=/src/test/results/measurements.jsonl -e BB_IT_WRITE_FIXTURE="${BB_IT_WRITE_FIXTURE:-}" -e BB_IT_RCLONE_DIR_CACHE="${BB_IT_RCLONE_DIR_CACHE:-}" \
  -e GOFLAGS=-buildvcs=false -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod \
  -v "$PWD:/src" -v bbit-gocache:/cache \
  brewless-backup-it:local \
  go test -tags integration -count=1 -timeout 120m -v ./test/integration/ "$@"
