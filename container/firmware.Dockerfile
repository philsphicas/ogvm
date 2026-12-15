# syntax=docker/dockerfile:1
# A firmware image: an ogvm image with an Opengear firmware bundle in it,
# for one platform and firmware version (it serves all of the platform's
# models; OGVM_MODEL picks one). A VM prepared in it uses its bundle unless
# OGVM_FIRMWARE names a bundle, which must be the same one.
#
# The build verifies the bundle as preparing a VM does (its signature and
# every image in it), and that the base has what it needs (the OM2200 BIOS,
# or the CM8100 ogvm kernel for the firmware's kernel). It also checks the
# build arguments against the bundle, so the labels, from which callers
# take the image's tag, are what the build verified. (Without labels, three
# lines do the same: see the README's Firmware section.) `ogvm
# firmware-info`, run in the base image, prints them:
#
#   docker run --rm --network none -v "$PWD/x.raucb:/x.raucb:ro" BASE firmware-info /x.raucb
#
# and the build takes the bundle from the build context (BuildKit):
#
#   docker build -f container/firmware.Dockerfile \
#     --build-arg BASE=ghcr.io/philsphicas/ogvm:VERSION --build-arg BUNDLE=x.raucb \
#     --build-arg PLATFORM=... --build-arg FIRMWARE=... --build-arg OGVM=... --build-arg SHA256=... \
#     -t ogvm-PLATFORM:FIRMWARE-ogvmOGVM DIR_WITH_THE_BUNDLE
#
# make firmware-image does both. The image holds proprietary firmware:
# push it only to a private registry.

ARG BASE=ogvm:dev
FROM ${BASE}
# The bundle, in the build context.
ARG BUNDLE=firmware.raucb
# What the bundle must be.
ARG PLATFORM
ARG FIRMWARE
ARG OGVM
ARG SHA256
# COPY --chmod would also give a directory it creates the bundle's mode.
RUN install -d -m 0755 /usr/share/ogvm-firmware
COPY --chmod=0444 ${BUNDLE} /usr/share/ogvm-firmware/firmware.raucb
RUN test -n "$PLATFORM" && test -n "$FIRMWARE" && test -n "$OGVM" && test -n "$SHA256" || \
      { echo "set the build arguments PLATFORM, FIRMWARE, OGVM and SHA256 (see ogvm firmware-info)" >&2; exit 1; }; \
    /usr/local/bin/ogvm firmware-info -platform "$PLATFORM" -firmware "$FIRMWARE" -ogvm "$OGVM" -sha256 "$SHA256" \
      /usr/share/ogvm-firmware/firmware.raucb
LABEL org.opencontainers.image.title="ogvm-${PLATFORM}" \
      org.opencontainers.image.description="ogvm with Opengear ${PLATFORM} firmware ${FIRMWARE}. Not affiliated with Opengear." \
      org.opencontainers.image.version="${FIRMWARE}-ogvm${OGVM}" \
      io.github.philsphicas.ogvm.platform="${PLATFORM}" \
      io.github.philsphicas.ogvm.firmware="${FIRMWARE}" \
      io.github.philsphicas.ogvm.version="${OGVM}" \
      io.github.philsphicas.ogvm.bundle-sha256="${SHA256}"
