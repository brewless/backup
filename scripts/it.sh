#!/usr/bin/env bash
# Runs the integration tests against MinIO (Object Lock), PostgreSQL 15–18
# with pgvector and MariaDB 11, in containers on a private network.
# Works with docker or podman: CONTAINER=podman scripts/it.sh
#
#   scripts/it.sh                 all integration tests
#   scripts/it.sh -run TestT13    a selection (go test flags)
#   BB_IT_MEASURE=1 scripts/it.sh -run TestMeasure   the phase 0 measurements
#   BB_IT_TIMEOUT=6h scripts/it.sh   a longer go test timeout (big measurements)
#   BB_IT_NAME=bbit2 scripts/it.sh   own container names, so two runs (two
#                                    checkouts) on one machine leave each other alone
set -euo pipefail
cd "$(dirname "$0")/.."
C="${CONTAINER:-$(command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1 && echo docker || echo podman)}"
N="${BB_IT_NAME:-bbit}"
NET=$N
KEEP="${BB_IT_KEEP:-}"
MINIO_IMAGE="${MINIO_IMAGE:-cgr.dev/chainguard/minio@sha256:3d31f083d667321d205e35b7aa3cb924677b65428b52843d158a38c2a204070a}"
PG_IMAGES="${PG_IMAGES:-15 16 17 18}"
MARIADB_IMAGE="${MARIADB_IMAGE:-docker.io/library/mariadb:11}"

cleanup() {
  if [ -z "$KEEP" ]; then
    $C rm -f $N-minio $N-mariadb $(for v in $PG_IMAGES; do echo "$N-pg$v"; done) >/dev/null 2>&1 || true
    $C network rm $NET >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT
cleanup
$C network create $NET >/dev/null

$C run -d --name $N-minio --network $NET -e MINIO_ROOT_USER=bbit-root -e MINIO_ROOT_PASSWORD=bbit-root-secret-123 \
  "$MINIO_IMAGE" server /data --address :9000 >/dev/null

# The runner identity of contract "Identities": in a repository write
# everywhere, delete only under locks/ and .brewless-test/; in the state
# bucket read everything, write only status.json, runs/, kit/ and handover/,
# delete only requests/, runs/ and handover/. At Scaleway these are bucket
# policies; MinIO applies bucket policies to anonymous requests only, so here
# the same statements are the user's policy.
RUNNER_POLICY='{"Version":"2012-10-17","Statement":[
{"Effect":"Allow","Action":["s3:ListBucket","s3:ListBucketVersions","s3:GetBucketLocation","s3:GetBucketVersioning","s3:GetBucketObjectLockConfiguration","s3:ListBucketMultipartUploads"],"Resource":["arn:aws:s3:::*"]},
{"Effect":"Allow","Action":["s3:GetObject","s3:GetObjectVersion"],"Resource":["arn:aws:s3:::*/*"]},
{"Effect":"Allow","Action":["s3:PutObject","s3:AbortMultipartUpload","s3:ListMultipartUploadParts"],"Resource":["arn:aws:s3:::dest-*/*","arn:aws:s3:::state-*/*/status.json","arn:aws:s3:::state-*/*/runs/*","arn:aws:s3:::state-*/*/kit/*","arn:aws:s3:::state-*/*/handover/*"]},
{"Effect":"Allow","Action":["s3:DeleteObject"],"Resource":["arn:aws:s3:::dest-*/repo/locks/*","arn:aws:s3:::dest-*/repo/.brewless-test/*","arn:aws:s3:::state-*/*/requests/*","arn:aws:s3:::state-*/*/runs/*","arn:aws:s3:::state-*/*/handover/*"]}]}'
for i in $(seq 1 30); do
  $C exec $N-minio mc alias set it http://127.0.0.1:9000 bbit-root bbit-root-secret-123 >/dev/null 2>&1 && break
  sleep 1
done
$C exec $N-minio sh -c "printf '%s' '$RUNNER_POLICY' > /tmp/runner.json &&
  mc admin user add it bbit-runner bbit-runner-secret-123 >/dev/null &&
  mc admin policy create it bbit-runner /tmp/runner.json >/dev/null &&
  mc admin policy attach it bbit-runner --user bbit-runner >/dev/null"
for v in $PG_IMAGES; do
  $C run -d --name "$N-pg$v" --network $NET -e POSTGRES_PASSWORD=bbit-pg-pass -e POSTGRES_DB=app \
    "docker.io/pgvector/pgvector:pg$v" -c shared_buffers=64MB -c max_wal_size=2GB >/dev/null
done
$C run -d --name $N-mariadb --network $NET -e MARIADB_ROOT_PASSWORD=bbit-maria-pass -e MARIADB_DATABASE=app \
  "$MARIADB_IMAGE" >/dev/null

$C build --target it -t brewless-backup-it:$N . >/dev/null

PGS=""
for v in $PG_IMAGES; do PGS="$PGS $N-pg$v:$v"; done
# --init reaps orphans, as a real job's end does: a killed run's restic must
# not linger as a zombie whose PID keeps its lock looking alive (TestInterruptedRun).
$C run --rm --init --network $NET \
  --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined \
  -e BB_IT_S3=http://$N-minio:9000 -e BB_IT_S3_ACCESS=bbit-root -e BB_IT_S3_SECRET=bbit-root-secret-123 \
  -e BB_IT_S3_RUNNER_ACCESS=bbit-runner -e BB_IT_S3_RUNNER_SECRET=bbit-runner-secret-123 \
  -e BB_IT_PG="$PGS" -e BB_IT_PG_PASSWORD=bbit-pg-pass \
  -e BB_IT_MARIADB=$N-mariadb -e BB_IT_MARIADB_PASSWORD=bbit-maria-pass \
  -e BB_IT_MEASURE="${BB_IT_MEASURE:-}" -e BB_IT_OBJECTS="${BB_IT_OBJECTS:-}" -e BB_IT_DB_MB="${BB_IT_DB_MB:-}" \
  -e BB_IT_RESULTS=/src/test/results/measurements.jsonl -e BB_IT_WRITE_FIXTURE="${BB_IT_WRITE_FIXTURE:-}" -e BB_IT_RCLONE_DIR_CACHE="${BB_IT_RCLONE_DIR_CACHE:-}" \
  -e GOFLAGS=-buildvcs=false -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod \
  -v "$PWD:/src" -v bbit-gocache:/cache \
  brewless-backup-it:$N \
  go test -tags integration -count=1 -timeout "${BB_IT_TIMEOUT:-120m}" -v ./test/integration/ "$@"
