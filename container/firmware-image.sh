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
bundle=$1
base=${2:-ogvm:dev}
[ -f "$bundle" ] || { echo "$bundle is not a file" >&2; exit 1; }

# A private copy of the bundle, read and built from, so that a change to
# the original cannot make the image differ from its tag. The build context
# holds it alone, whatever is beside the original (such as a .dockerignore).
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT
trap 'exit 1' HUP INT TERM
cp -- "$bundle" "$context/firmware.raucb"

# The bundle goes to the container on its input, so that this works with a
# remote Docker daemon too.
manifest=$(docker run -i --rm --network none --entrypoint sh "$base" \
	-c 'cat >/tmp/firmware.raucb && unsquashfs -cat /tmp/firmware.raucb manifest.raucm' <"$context/firmware.raucb")
# The manifest's platform and version, read as ogvm reads them: an INI
# file without duplicate sections or keys; the platform is that of the first
# compatible it knows.
info=$(printf '%s\n' "$manifest" | awk '
	{ line = $0; gsub(/^[[:space:]]+|[[:space:]]+$/, "", line) }
	line == "" || line ~ /^[#;]/ { next }
	line ~ /^\[.*\]$/ {
		section = substr(line, 2, length(line) - 2)
		if (section in sections) bad = 1
		sections[section] = 1; next
	}
	section == "" || !index(line, "=") { bad = 1; next }
	{
		k = substr(line, 1, index(line, "=") - 1); v = substr(line, index(line, "=") + 1)
		gsub(/^[[:space:]]+|[[:space:]]+$/, "", k); gsub(/^[[:space:]]+|[[:space:]]+$/, "", v)
		if ((section, k) in fields) bad = 1
		fields[section, k] = v
	}
	END {
		if (bad) exit 1
		n = split(fields["update", "compatible"], c, /[[:space:]]+/)
		for (i = 1; i <= n && p == ""; i++) {
			if (c[i] == "opengear-ogpuma") p = "om2200"
			if (c[i] == "opengear-ogarmada") p = "cm8100"
		}
		print p, fields["update", "version"]
	}') ||
	{ echo "$bundle has a manifest ogvm cannot read" >&2; exit 1; }
platform=${info%% *}
firmware=${info#* }
case $platform in
om2200 | cm8100) ;;
*) echo "$bundle is not OM2200 or CM8100 firmware" >&2; exit 1 ;;
esac
printf '%s\n' "$firmware" | grep -Eqx '[0-9A-Za-z._-]+' || { echo "unexpected firmware version '$firmware'" >&2; exit 1; }
ogvm=$(docker run --rm "$base" version | sed -n 's/^ogvm //p')
printf '%s\n' "$ogvm" | grep -Eqx '[0-9A-Za-z._-]+' || { echo "unexpected ogvm version '$ogvm'" >&2; exit 1; }
tag=ogvm-$platform:$firmware-ogvm$ogvm

docker build -f "$(dirname "$0")/firmware.Dockerfile" --build-arg BASE="$base" \
	-t "$tag" -t "ogvm-$platform:$firmware" "$context"
echo "built $tag"
