# syntax=docker/dockerfile:1.7
#
# ghcr.io/brewless/brewless-backup: the runner with pinned restic, rclone,
# PostgreSQL 18 client tools (dump servers 15–18) and the MariaDB client.
#
# Reproducibility: base images pinned by digest, tools pinned by version and
# SHA-256 (build/tools.lock) and checked against their signed SHA256SUMS,
# the Go binary built with -trimpath and no build id, and timestamps set
# from SOURCE_DATE_EPOCH by the release workflow (rewrite-timestamp).

ARG GO_IMAGE=docker.io/library/golang:1.27-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28
ARG BASE_IMAGE=docker.io/library/debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

# ---- the Go binary ----
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -buildvcs=false \
      -ldflags "-s -w -buildid= -X github.com/brewless/backup/internal/version.Version=${VERSION} -X github.com/brewless/backup/internal/version.Commit=${COMMIT}" \
      -o /out/brewless-backup ./cmd/brewless-backup

# ---- restic and rclone, verified ----
FROM ${BASE_IMAGE} AS tools
ARG TARGETARCH
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl gpg gpgv bzip2 unzip \
 && rm -rf /var/lib/apt/lists/*
COPY build/tools.lock /build/tools.lock
COPY build/keys/ /build/keys/
COPY build/fetch-tools.sh /build/fetch-tools.sh
RUN sh /build/fetch-tools.sh "${TARGETARCH}" /out

# ---- the client binaries, without the packages' Perl wrappers ----
# postgresql-client-common and mariadb-client depend on Perl (~50 MB) for
# wrapper scripts the runner never uses; the binaries only need libpq5 and
# the libraries of mariadb-client-core, which the runner image installs.
FROM ${BASE_IMAGE} AS clients
COPY build/keys/pgdg.asc /usr/share/keyrings/pgdg.asc
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && echo "deb [signed-by=/usr/share/keyrings/pgdg.asc] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main" > /etc/apt/sources.list.d/pgdg.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client-18 mariadb-client \
 && mkdir /clients \
 && cp /usr/lib/postgresql/18/bin/pg_dump /usr/lib/postgresql/18/bin/pg_restore /usr/lib/postgresql/18/bin/psql /usr/bin/mariadb-dump /clients/

# ---- integration tests (CI and scripts/it.sh), not shipped ----
FROM ${GO_IMAGE} AS it
COPY build/keys/pgdg.asc /usr/share/keyrings/pgdg.asc
RUN echo "deb [signed-by=/usr/share/keyrings/pgdg.asc] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main" > /etc/apt/sources.list.d/pgdg.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends postgresql-client-18 mariadb-client fuse3 \
 && rm -rf /var/lib/apt/lists/*
COPY --from=tools /out/restic /out/rclone /usr/local/bin/
WORKDIR /src

# ---- the runner image ----
FROM ${BASE_IMAGE}
COPY build/keys/pgdg.asc /usr/share/keyrings/pgdg.asc
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates \
 && echo "deb [signed-by=/usr/share/keyrings/pgdg.asc] https://apt.postgresql.org/pub/repos/apt trixie-pgdg main" > /etc/apt/sources.list.d/pgdg.list \
 && apt-get update \
 && apt-get install -y --no-install-recommends tzdata fuse3 libpq5 liblz4-1 libreadline8t64 libzstd1 zlib1g mariadb-client-core \
 && rm -rf /var/lib/apt/lists/* /var/cache/apt/* /var/log/* /usr/share/doc/*/changelog* /usr/share/man/* \
 && echo user_allow_other >> /etc/fuse.conf
COPY --from=tools /out/restic /out/rclone /usr/local/bin/
COPY --from=clients /clients/ /usr/local/bin/
COPY --from=build /out/brewless-backup /usr/local/bin/brewless-backup
COPY LICENSE NOTICE /usr/share/doc/brewless-backup/
COPY licenses/ /usr/share/doc/brewless-backup/licenses/
ENV PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
    HOME=/var/lib/brewless-backup \
    TMPDIR=/var/lib/brewless-backup/tmp
RUN mkdir -p /var/lib/brewless-backup/tmp
# The runner runs as root, as the FUSE probe did (pilot, 3 December 2026).
# The mount also needs CAP_SYS_ADMIN, as root too: rclone goes through
# fusermount3, which the kernel refuses without it. The job is the only process in its container,
# sees only the secrets and buckets its identity is given, and never runs
# customer code; root inside it widens nothing outside the container.
WORKDIR /var/lib/brewless-backup
LABEL org.opencontainers.image.source="https://github.com/brewless/backup" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.title="brewless-backup" \
      org.opencontainers.image.description="Backups into your own buckets with restic and rclone; the same binary restores without Brewless"
ENTRYPOINT ["/usr/local/bin/brewless-backup"]
CMD ["help"]
