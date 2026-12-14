# ogvm's base image: ogvm, its pinned QEMU build and the OM2200 BIOS (a
# read-only, hash-checked asset store in /usr/share/ogvm), and the programs
# ogvm runs. It holds no firmware: mount a bundle and name it with
# OGVM_FIRMWARE, or build a firmware image FROM this one.
#
#   docker build -f container/Dockerfile -t ogvm .

ARG GO_IMAGE=golang:1.26-trixie@sha256:d4ca7b1da911392371dfaa6475e733b7a6426da36ab8d28ccc7b0899c8191cf9
ARG BASE_IMAGE=debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0

FROM --platform=linux/amd64 ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${VERSION}" -o /out/ogvm ./cmd/ogvm

FROM --platform=linux/amd64 ${GO_IMAGE} AS assets
WORKDIR /src
COPY internal/assets/assets.txt internal/assets/assets.txt
COPY container/fetch-assets.sh container/fetch-assets.sh
RUN sh container/fetch-assets.sh /out/ogvm

# The assets are x86-64 builds.
FROM --platform=linux/amd64 ${BASE_IMAGE}
RUN set -eu; \
    apt-get update; \
    apt-get install -y --no-install-recommends e2fsprogs fdisk squashfs-tools swtpm tini; \
    rm -rf /var/lib/apt/lists/*; \
    groupadd --gid 1000 ogvm; \
    useradd --uid 1000 --gid 1000 --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin ogvm; \
    install -d -o 1000 -g 1000 -m 0755 /data; \
    install -d -m 0755 /etc/ogvm; \
    echo 'This file marks the ogvm container image.' > /etc/ogvm/container
COPY --from=assets /out/ogvm /usr/share/ogvm
COPY --from=build /out/ogvm /usr/local/bin/ogvm
COPY LICENSE /usr/share/doc/ogvm/LICENSE
VOLUME /data
# ogvm run starts as root only to give /data (and a console directory under
# a mounted /consoles) to UID 1000 and to find the group of /dev/kvm; it
# then runs the VM as 1000:1000 with that group.
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ogvm"]
CMD ["run"]
LABEL org.opencontainers.image.title="ogvm" \
      org.opencontainers.image.description="Opengear console servers as VMs; firmware not included. Not affiliated with Opengear." \
      org.opencontainers.image.source="https://github.com/philsphicas/ogvm"
