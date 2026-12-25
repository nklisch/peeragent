#!/usr/bin/env sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
PUBLISH=0

if [ "${1:-}" = "--publish" ]; then
  PUBLISH=1
  shift
fi

VERSION=${1:-}
if [ -z "$VERSION" ]; then
  VERSION=$(awk -F'"' '/"version"[[:space:]]*:/ { print $4; exit }' "$ROOT/.claude-plugin/plugin.json")
fi
VERSION=${VERSION#v}
VERSION=${VERSION%%+*}

if [ -z "$VERSION" ]; then
  echo "release version is required" >&2
  exit 2
fi

# The binaries report the source's version: a tag on another commit would
# publish one release under another's number.
SOURCE=$(awk -F'"' '/^const Version = / { print $2; exit }' "$ROOT/internal/version/version.go")
if [ "$SOURCE" != "$VERSION" ]; then
  echo "release $VERSION refused: this source is version $SOURCE" >&2
  exit 2
fi

OUT="$ROOT/dist/release"
BUILD="$OUT/build"
rm -rf "$OUT"
mkdir -p "$BUILD"

build_target() {
  goos=$1
  goarch=$2
  target="$goos-$goarch"
  dir="$BUILD/$target"
  mkdir -p "$dir"
  echo "building $target"
  CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$dir/peeragent" "$ROOT/cmd/peeragent"
  tar -C "$dir" -czf "$OUT/peeragent_${VERSION}_${goos}_${goarch}.tar.gz" peeragent
}

build_target linux amd64
build_target linux arm64
build_target darwin amd64
build_target darwin arm64

(
  cd "$OUT"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum peeragent_*.tar.gz > checksums.txt
  else
    shasum -a 256 peeragent_*.tar.gz > checksums.txt
  fi
)

rm -rf "$BUILD"

echo "release artifacts written to $OUT"

if [ "$PUBLISH" -eq 1 ]; then
  if ! command -v gh >/dev/null 2>&1; then
    echo "gh is required for --publish" >&2
    exit 2
  fi
  tag="v$VERSION"
  target_args=""
  if [ -n "${GITHUB_SHA:-}" ]; then
    target_args="--target $GITHUB_SHA"
  fi
  if gh release view "$tag" >/dev/null 2>&1; then
    gh release upload "$tag" "$OUT"/* --clobber
  else
    # shellcheck disable=SC2086
    gh release create "$tag" $target_args "$OUT"/*       --title "peeragent $tag"       --notes "Prebuilt peeragent binaries for $tag. Use these for manual install on platforms without a committed plugin binary."
  fi
fi
