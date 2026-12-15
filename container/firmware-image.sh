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

# A private copy of the bundle, read and built from, so that a change to
# the original cannot make the image differ from its tag. The build context
# holds it alone, whatever is beside the original (such as a .dockerignore).
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
trap 'exit 1' HUP INT TERM
cp "$bundle" "$context/firmware.raucb"

# The bundle goes to the container on its input, so that this works with a
# remote Docker daemon too.
manifest=$(docker run -i --rm --network none --entrypoint sh "$base" \
	-c 'cat >/tmp/firmware.raucb && unsquashfs -cat /tmp/firmware.raucb manifest.raucm' <"$context/firmware.raucb")
# field KEY: the value of KEY in the manifest's [update] section, trimmed,
# with each run of whitespace in it made one space.
field() {
	printf '%s\n' "$manifest" | awk -v key="$1" '
		/^[[:space:]]*\[/ { section = $0; gsub(/[[:space:]]/, "", section); next }
		section == "[update]" && index($0, "=") {
			k = substr($0, 1, index($0, "=") - 1); v = substr($0, index($0, "=") + 1)
			gsub(/^[[:space:]]+|[[:space:]]+$/, "", k); gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
			gsub(/[[:space:]]+/, " ", v)
			if (k == key) { print v; exit }
		}'
}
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

docker build -f "$(dirname "$0")/firmware.Dockerfile" --build-arg BASE="$base" \
	-t "$tag" -t "ogvm-$platform:$firmware" "$context"
echo "built $tag"
