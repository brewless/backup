# Bundled third-party programs

The image `ghcr.io/brewless/brewless-backup` and the release archives ship
these programs unchanged, as separate binaries the runner calls:

| Program | Version | Licence | File |
| --- | --- | --- | --- |
| restic | see `build/tools.lock` | BSD 2-Clause | `restic-LICENSE.txt` |
| rclone | see `build/tools.lock` | MIT | `rclone-COPYING.txt` |

Both are downloaded at build time and verified against their projects'
signed `SHA256SUMS` and the SHA-256 pinned in `build/tools.lock`
(`build/fetch-tools.sh`). The full list of packages in the image, with
licences, is the SBOM attached to each release.
