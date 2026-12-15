#!/bin/sh
# Builds a firmware image from a local firmware bundle with
# container/firmware.Dockerfile, and tags it ogvm-PLATFORM:FIRMWARE-ogvmVERSION
# (and ogvm-PLATFORM:FIRMWARE). It pushes nothing.
#
#   container/firmware-image.sh BUNDLE [BASE]
#
# BASE is the ogvm image to build on, by default ogvm:dev (make image).
set -eu
if [ $# -lt 1 ] || [ $# -gt 2 ]; then
	echo "usage: $0 BUNDLE [BASE]" >&2
	exit 2
fi
bundle=$(realpath "$1")
base=${2:-ogvm:dev}
[ -f "$bundle" ] || { echo "$bundle is not a file" >&2; exit 1; }

# What the bundle is, as the base sees it; this verifies it too.
info=$(docker run --rm --network none -v "$bundle:/firmware.raucb:ro" "$base" firmware-info /firmware.raucb)
get() { printf '%s\n' "$info" | sed -n "s/^$1=//p"; }
platform=$(get platform) firmware=$(get firmware) ogvm=$(get ogvm) sha256=$(get sha256) tag=$(get tag)

# The build context holds the bundle alone, whatever is beside it (such as
# a .dockerignore): a hard link if it can be, else a copy.
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
trap 'exit 1' HUP INT TERM
ln "$bundle" "$context/firmware.raucb" 2>/dev/null || cp "$bundle" "$context/firmware.raucb"

docker build -f "$(dirname "$0")/firmware.Dockerfile" \
	--build-arg BASE="$base" --build-arg BUNDLE=firmware.raucb \
	--build-arg PLATFORM="$platform" --build-arg FIRMWARE="$firmware" \
	--build-arg OGVM="$ogvm" --build-arg SHA256="$sha256" \
	-t "$tag" -t "ogvm-$platform:$firmware" "$context"
echo "built $tag"
