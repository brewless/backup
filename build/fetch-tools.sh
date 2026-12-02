#!/bin/sh
# Downloads restic and rclone for an architecture and verifies each twice:
# the signed SHA256SUMS of the project (GPG key in build/keys, fingerprint
# in build/tools.lock) and the SHA-256 pinned in build/tools.lock.
# Usage: fetch-tools.sh amd64|arm64 OUTDIR
set -eu
arch="$1"
out="$2"
here="$(cd "$(dirname "$0")" && pwd)"
. "$here/tools.lock"
ARCH=$(echo "$arch" | tr a-z A-Z)
work=$(mktemp -d)
export GNUPGHOME="$work/gnupg"
mkdir -m 700 "$GNUPGHOME"
mkdir -p "$out"
cd "$work"

fingerprint_ok() { # key file, expected fingerprint
  got=$(gpg --show-keys --with-colons "$1" | awk -F: '/^fpr/ {print $10}')
  echo "$got" | grep -qx "$2" || { echo "unexpected key in $1" >&2; exit 1; }
}

# restic: SHA256SUMS with a detached signature.
fingerprint_ok "$here/keys/restic.asc" "$RESTIC_GPG_FINGERPRINT"
gpg --batch --import "$here/keys/restic.asc" 2>/dev/null || true
base="https://github.com/restic/restic/releases/download/v${RESTIC_VERSION}"
file="restic_${RESTIC_VERSION}_linux_${arch}.bz2"
curl -fsSLO "$base/$file" -O "$base/SHA256SUMS" -O "$base/SHA256SUMS.asc"
gpg --batch --status-fd 1 --verify SHA256SUMS.asc SHA256SUMS | grep -q "VALIDSIG $RESTIC_GPG_FINGERPRINT"
grep " $file\$" SHA256SUMS | sha256sum -c -
eval "pinned=\$RESTIC_SHA256_$ARCH"
echo "$pinned  $file" | sha256sum -c -
bunzip2 -c "$file" > "$out/restic"
chmod 0755 "$out/restic"
rm -f SHA256SUMS SHA256SUMS.asc

# rclone: a clear-signed SHA256SUMS.
fingerprint_ok "$here/keys/rclone.asc" "$RCLONE_GPG_FINGERPRINT"
gpg --batch --import "$here/keys/rclone.asc" 2>/dev/null || true
base="https://downloads.rclone.org/v${RCLONE_VERSION}"
file="rclone-v${RCLONE_VERSION}-linux-${arch}.zip"
curl -fsSLO "$base/$file" -O "$base/SHA256SUMS"
gpg --batch --status-fd 1 --verify SHA256SUMS | grep -q "VALIDSIG $RCLONE_GPG_FINGERPRINT"
grep " $file\$" SHA256SUMS | sha256sum -c -
eval "pinned=\$RCLONE_SHA256_$ARCH"
echo "$pinned  $file" | sha256sum -c -
unzip -q "$file"
install -m 0755 "rclone-v${RCLONE_VERSION}-linux-${arch}/rclone" "$out/rclone"

# Run them only where they can run: the arm64 tools on an amd64 host (CI) are
# verified by checksum and signature, not executed.
case "$(uname -m)" in x86_64) host=amd64 ;; aarch64|arm64) host=arm64 ;; *) host= ;; esac
if [ "$host" = "$arch" ]; then
  "$out/restic" version
  "$out/rclone" version | head -1
else
  echo "not running the $arch binaries here (host: ${host:-unknown})"
fi
rm -rf "$work"
