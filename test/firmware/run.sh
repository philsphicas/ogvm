#!/bin/bash
# From the repository root, after building IMAGE with container/Dockerfile.
set -euo pipefail
image=${IMAGE:-ogvm:dev}
cache=${XDG_CACHE_HOME:-$HOME/.cache}/ogvm-testfw
mkdir -p "$cache"
work=$(mktemp -d "${TMPDIR:-/tmp}/ogvm-testfw.XXXXXXXX")
tools=ogvm-testfw:tools-${work##*.}
compiler=ogvm-testfw:go-${work##*.}
cleanup() {
	docker image rm "$tools" "$compiler" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

docker build -q --provenance=false -t "$tools" test/firmware
docker run --rm --user "$(id -u):$(id -g)" -e HOME=/tmp \
	-v "$PWD/test/firmware:/src:ro" -v "$PWD/internal/assets/assets.txt:/assets.txt:ro" \
	-v "$cache:/cache" -v "$work:/out" "$tools"

# Reuse the image's actual build stage, including its Go, modules and sources.
# Neither the private key nor the test executable ever enters an image.
stamp=$(docker run --rm --network none "$image" version)
version=$(sed -n 's/^ogvm //p' <<<"$stamp")
commit=$(sed -n 's/^commit //p' <<<"$stamp")
test -n "$version"
docker build -q --provenance=false -f container/Dockerfile --target build \
	--build-arg VERSION="$version" --build-arg COMMIT="$commit" -t "$compiler" .
docker run --rm --network none -e CGO_ENABLED=0 \
	-v "$PWD/test/firmware:/src/test/firmware:ro" -v "$work:/out" "$compiler" \
	sh -ec '
		go build -trimpath -tags=ogvm_testfw \
			-ldflags "-X main.version=$1 -X main.commit=$2 -X github.com/philsphicas/ogvm/internal/bundle.testSigner=$(cat /out/pin)" \
			-o /out/ogvm ./cmd/ogvm
		go test -c -o /out/firmware.test ./test/firmware
	' sh "$version" "$commit"

# The image runs the VM as 1000:1000, not necessarily the caller. The test
# needs its private VM files and sockets, as well as access to Docker. Keep
# all peer interfaces and HTTP listeners in a network namespace of our own.
sudo env TMPDIR="$work" unshare --net -- "$work/firmware.test" \
	-test.v -test.timeout=10m -test.parallel=3 -image "$image" -fixtures "$work"
