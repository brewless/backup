#!/usr/bin/env bash
# The acceptance limits of BL-394: image ≤ 300 MB, start in under 5 s.
# Usage: scripts/image-check.sh IMAGE   (CONTAINER=podman for podman)
set -euo pipefail
C="${CONTAINER:-docker}"
img="$1"
bytes=$($C image inspect "$img" --format '{{.Size}}')
mb=$(( bytes / 1000000 ))
echo "image size: ${mb} MB (uncompressed)"
[ "$mb" -le 300 ] || { echo "image is over 300 MB" >&2; exit 1; }
worst=0
for i in 1 2 3 4 5; do
  s=$(date +%s%N)
  $C run --rm "$img" version >/dev/null
  e=$(date +%s%N)
  ms=$(( (e - s) / 1000000 ))
  echo "start → exit run $i: ${ms} ms"
  [ "$ms" -gt "$worst" ] && worst=$ms
done
[ "$worst" -lt 5000 ] || { echo "start-up took ${worst} ms" >&2; exit 1; }
# GitHub's runners confine containers with AppArmor, which refuses a FUSE
# mount even with /dev/fuse and CAP_SYS_ADMIN; the Instance runs unconfined.
$C run --rm --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor=unconfined "$img" selftest --offline
