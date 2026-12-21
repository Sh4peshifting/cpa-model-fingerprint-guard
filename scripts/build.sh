#!/usr/bin/env bash
set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

revision=103600fbfaab6fc03487810d52a11ab918a3ee0b
version="${MFG_VERSION:-$(cat VERSION)-dev}"
target_os="$(go env GOOS)"
target_arch="$(go env GOARCH)"
case "$target_os" in
  linux|freebsd) extension=so ;;
  darwin) extension=dylib ;;
  windows) extension=dll ;;
  *) printf 'Unsupported plugin target: %s\n' "$target_os" >&2; exit 1 ;;
esac
if [[ ! "$version" =~ ^[0-9][0-9A-Za-z.+-]*$ ]]; then
  printf 'Invalid plugin version: %s\n' "$version" >&2
  exit 1
fi

scratch="$(mktemp -d)"
trap 'rm -rf -- "$scratch"' EXIT
upstream="${MFG_REFERENCE_REPO:-$scratch/upstream}"
if [[ -z "${MFG_REFERENCE_REPO:-}" ]]; then
  git init -q "$upstream"
  git -C "$upstream" fetch -q --depth 1 https://github.com/Ikaleio/dubias.git "$revision"
fi
mkdir -p internal/fingerprint/reference
for entry in unified_bank.json shared_detector.bin; do
  git -C "$upstream" show "$revision:data/$entry" > "$scratch/$entry"
done
python3 - "$scratch" <<'PY'
import hashlib
from pathlib import Path
import sys

expected = {
    "unified_bank.json": "8127ed83d3f881d15990720f36a0ba89bedaf037604fced895665701256698ab",
    "shared_detector.bin": "fcb574e118f6ed1a5d60594284125d9fa9c69ff1dc286b7b94fd7bf162646fd2",
}
root = Path(sys.argv[1])
for name, checksum in expected.items():
    with (root / name).open("rb") as file:
        if hashlib.file_digest(file, "sha256").hexdigest() != checksum:
            raise SystemExit(f"Reference checksum mismatch: {name}")
PY
for entry in unified_bank.json shared_detector.bin; do
  gzip -n -c "$scratch/$entry" > "internal/fingerprint/reference/$entry.gz"
done

dir="${MFG_DIST:-dist}/$target_os-$target_arch"
mkdir -p -- "$dir"
artifact="$dir/model-fingerprint-guard-v$version.$extension"
CGO_ENABLED=1 go build -trimpath -buildvcs=false -tags reference_embedded -buildmode=c-shared \
  -ldflags "-s -w -X main.releaseVersion=$version" -o "$artifact" ./cmd/model-fingerprint-guard
rm -f -- "${artifact%.*}.h"
printf '%s\n' "$artifact"
