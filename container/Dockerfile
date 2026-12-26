# ogvm's base image: ogvm, its pinned QEMU builds, the OM2200 BIOS and the
# CM8100 ogvm kernels (a read-only, hash-checked asset store in
# /usr/share/ogvm), and the programs ogvm runs. It holds no firmware: mount
# a bundle at /firmware.raucb, or build a firmware image FROM this one.
#
#   docker build -f container/Dockerfile -t ogvm .

# Microsoft Go, with its default system crypto: ogvm's crypto is the
# runtime base's OpenSSL, so the binary needs glibc and libcrypto.so.3 even
# with CGO_ENABLED=0.
ARG GO_IMAGE=mcr.microsoft.com/oss/go/microsoft/golang:1.27.5-azurelinux3.0@sha256:42dd2305459cb81b280e8948ee529446bc331023be00904f5c1f1c71d44f4f52
ARG BASE_IMAGE=mcr.microsoft.com/azurelinux/base/core:3.0@sha256:3d80808f5246bec33b0ba1c13c11ae5639fb322520b4781a8ca8e061e3817cf9

FROM --platform=linux/amd64 ${GO_IMAGE} AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
# The commit built, which ogvm version reports with the version.
ARG COMMIT=
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/ogvm ./cmd/ogvm
# The license notices of Go, of the modules vendored into Go (such as its
# OpenSSL backend) and of the Go modules built into ogvm.
RUN set -eu; \
    goroot=$(go env GOROOT); \
    vendored=$(sed -n 's/^# \([^ ]*\) [^ ]*$/\1/p' "$goroot/src/vendor/modules.txt"); \
    test -n "$vendored"; \
    modules=$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/ogvm | sort -u); \
    { echo "go $goroot"; \
      for m in $vendored; do echo "go/vendor/$m $goroot/src/vendor/$m"; done; \
      echo "$modules"; } | \
    while read -r path dir; do \
      mkdir -p "/out/licenses/$path"; \
      cp "$dir"/LICENSE* "/out/licenses/$path/"; \
      for f in "$dir"/NOTICE* "$dir"/PATENTS*; do if [ -e "$f" ]; then cp "$f" "/out/licenses/$path/"; fi; done; \
    done

FROM --platform=linux/amd64 ${GO_IMAGE} AS assets
WORKDIR /src
COPY internal/assets/assets.txt internal/assets/assets.txt
COPY container/fetch-assets.sh container/fetch-assets.sh
RUN sh container/fetch-assets.sh /out/ogvm

# The assets are x86-64 builds.
FROM --platform=linux/amd64 ${BASE_IMAGE}
RUN set -eu; \
    tdnf install -y e2fsprogs openssl-libs shadow-utils squashfs-tools swtpm tini util-linux; \
    tdnf clean all; \
    groupadd --gid 1000 ogvm; \
    useradd --uid 1000 --gid 1000 --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin ogvm; \
    # The VM directory. Without a volume or folder mounted here, the VM is
    # kept in the container, and goes with it.
    install -d -o 1000 -g 1000 -m 0755 /data; \
    install -d -m 0755 /etc/ogvm; \
    # Where a firmware image's bundle goes: existing, so that COPY --chmod
    # does not give it the bundle's mode.
    install -d -m 0755 /usr/share/ogvm-firmware; \
    echo 'This file marks the ogvm container image.' > /etc/ogvm/container
COPY --from=assets /out/ogvm /usr/share/ogvm
COPY --from=build /out/ogvm /usr/local/bin/ogvm
COPY LICENSE /usr/share/doc/ogvm/LICENSE
COPY --from=build /out/licenses /usr/share/doc/ogvm/licenses
EXPOSE 443 22
# ogvm run starts as root to give /data (and a console directory under a
# mounted /consoles) to UID 1000 and to find the group of /dev/kvm; it then
# runs the VM as 1000:1000 with that group. The root process stays to wire
# the container's network links (with --cap-add NET_ADMIN and --device
# /dev/net/tun).
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/ogvm"]
CMD ["run"]
LABEL org.opencontainers.image.title="ogvm" \
      org.opencontainers.image.description="Opengear console servers as VMs; firmware not included. Not affiliated with Opengear." \
      org.opencontainers.image.source="https://github.com/philsphicas/ogvm"
