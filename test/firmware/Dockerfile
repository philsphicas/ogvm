# Build tools only. The keys and bundles never enter a Docker layer.
FROM ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09
RUN apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    bc bison bzip2 ca-certificates ccache curl flex gcc gcc-arm-linux-gnueabihf \
    libc6-dev libc6-dev-armhf-cross libelf-dev libssl-dev make openssh-client openssl rauc \
    squashfs-tools xz-utils >/dev/null
WORKDIR /src
ENTRYPOINT ["bash", "build.sh"]
