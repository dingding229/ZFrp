#!/bin/sh
# Executed from /src/backend inside the existing Go check container, never by image builds.
set -eu
mode=${1:?check or build}
case $mode in check|build) ;; *) exit 2;; esac
scratch=$(mktemp -d)
# vet executes from the package directory; it must exist on disk even when
# its Go files live in the overlay. The check snapshot is disposable.
mkdir -p /src/backend/cmd/o6-load
trap 'rm -rf "$scratch"; rmdir /src/backend/cmd/o6-load' EXIT
{
    printf '{"Replace":{'
    sep=
    for path in /src/tests/load/*.go; do
        name=${path##*/}
        target=cmd/o6-load
        [ "$name" != metrics.go ] || target=cmd/zfrp
        printf '%s"/src/backend/%s/%s":"%s"' "$sep" "$target" "$name" "$path"
        sep=,
    done
    printf '}}\n'
} >"$scratch/overlay.json"
overlay=$scratch/overlay.json
for path in /src/tests/load/*.go; do
    [ -z "$(gofmt -l "$path")" ] || { echo "Run remote.sh o6-fmt for $path" >&2; exit 1; }
done
go vet -overlay "$overlay" ./cmd/o6-load ./cmd/zfrp
go test -overlay "$overlay" ./cmd/o6-load
if [ "$mode" = build ]; then
    out=/src/.o6-bin
    mkdir -p "$out"
else
    out=$scratch
fi
go build -overlay "$overlay" -o "$out/o6-load" ./cmd/o6-load
go build -overlay "$overlay" -o "$out/zfrp-panel" ./cmd/zfrp
