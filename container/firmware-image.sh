#!/bin/sh
# Builds a firmware image from a local firmware bundle with
# container/firmware.Dockerfile and tags it ogvm-PLATFORM:FIRMWARE-ogvmVERSION
# and ogvm-PLATFORM:FIRMWARE. It pushes nothing.
#
#   container/firmware-image.sh BUNDLE [BASE]
#
# BASE is the ogvm image to build on, by default ogvm:dev (make image). The
# tag comes from the bundle's manifest, read with the base image's
# unsquashfs; ogvm verifies the bundle itself when it prepares a VM.
set -eu
if [ $# -lt 1 ] || [ $# -gt 2 ]; then
	echo "usage: $0 BUNDLE [BASE]" >&2
	exit 2
fi
bundle=$(realpath "$1")
base=${2:-ogvm:dev}
[ -f "$bundle" ] || { echo "$bundle is not a file" >&2; exit 1; }

manifest=$(docker run --rm --network none --entrypoint unsquashfs -v "$bundle:/firmware.raucb:ro" \
	"$base" -cat /firmware.raucb manifest.raucm)
field() { printf '%s\n' "$manifest" | sed -n "s/^$1=//p" | head -n 1; }
case " $(field compatible) " in
*" opengear-ogpuma "*) platform=om2200 ;;
*" opengear-ogarmada "*) platform=cm8100 ;;
*) echo "$bundle is not OM2200 or CM8100 firmware" >&2; exit 1 ;;
esac
firmware=$(field version)
ogvm=$(docker run --rm "$base" version | sed -n 's/^ogvm //p')
printf '%s\n' "$firmware" | grep -Eqx '[0-9A-Za-z._-]+' || { echo "unexpected firmware version '$firmware'" >&2; exit 1; }
printf '%s\n' "$ogvm" | grep -Eqx '[0-9A-Za-z._-]+' || { echo "unexpected ogvm version '$ogvm'" >&2; exit 1; }
tag=ogvm-$platform:$firmware-ogvm$ogvm

# The build context holds the bundle alone, whatever is beside it (such as
# a .dockerignore): a hard link if it can be, else a copy.
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
trap 'exit 1' HUP INT TERM
ln "$bundle" "$context/firmware.raucb" 2>/dev/null || cp "$bundle" "$context/firmware.raucb"

docker build -f "$(dirname "$0")/firmware.Dockerfile" --build-arg BASE="$base" \
	-t "$tag" -t "ogvm-$platform:$firmware" "$context"
echo "built $tag"
