# A firmware image: an ogvm image with an Opengear firmware bundle at the
# path where ogvm looks for one. It serves every model of the bundle's
# platform; OGVM_MODEL picks one, else the largest. ogvm verifies the bundle
# when it prepares a VM, as it verifies a mounted one.
#
#   docker build -f container/firmware.Dockerfile --build-arg BASE=ghcr.io/philsphicas/ogvm:VERSION DIR
#
# where DIR holds the bundle as firmware.raucb. make firmware-image does
# this for a local bundle. The image holds proprietary firmware: push it
# only to a private registry.
ARG BASE=ogvm:dev
FROM ${BASE}
COPY --chmod=0444 firmware.raucb /usr/share/ogvm-firmware/firmware.raucb
