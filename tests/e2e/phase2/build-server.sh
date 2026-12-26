#!/usr/bin/env bash
# Only compilation and image construction run under the shared build locks.
set -Eeuo pipefail
root=$1 src=$2 commit=$3
[[ $commit =~ ^[0-9a-f]{40}$ && -f $root/.zfrp-test-root && ! -L $root/.build.lock ]] || exit 2
short=${commit:0:12}
artifact="$root/zfrp-t2-artifacts-$commit"
builder="zfrp-t2-builder-$short"
compiler="zfrp-t2-compiler-$short"
extractor="zfrp-t2-extract-$short"
image="zfrp-t2:$commit"
# Never overwrite a directory or named Docker object that may belong to another run.
if [[ -e $artifact ]]; then echo 'Artifact directory already exists; refusing to overwrite' >&2; exit 1; fi
if timeout 10s docker image inspect "$image" >/dev/null 2>&1; then echo 'Image tag already exists; refusing to overwrite' >&2; exit 1; fi
for name in "$compiler" "$extractor"; do
  if timeout 10s docker container inspect "$name" >/dev/null 2>&1; then echo "Container $name already exists" >&2; exit 1; fi
done
if timeout 10s docker buildx inspect "$builder" >/dev/null 2>&1; then echo 'Builder already exists' >&2; exit 1; fi
# Fetch dependencies before taking the build locks.
timeout 300s docker pull -q golang:1.27-alpine
timeout 300s docker pull -q moby/buildkit:buildx-stable-1
mkdir -m 700 "$artifact"
printf '%s\n' "$commit" >"$artifact/.zfrp-t2-owner"
cleanup() {
  rc=$?
  trap - EXIT HUP INT TERM
  for name in "$compiler" "$extractor"; do
    owner=$(timeout 10s docker inspect -f '{{index .Config.Labels "zfrp.t2.owner"}}' "$name" 2>/dev/null || true)
    if [[ $owner == "$commit" ]]; then timeout 30s docker rm -f "$name" >/dev/null || rc=1; fi
  done
  timeout 60s docker buildx rm -f "$builder" >/dev/null 2>&1 || true
  if (( rc != 0 )); then
    image_owner=$(timeout 10s docker image inspect -f '{{index .Config.Labels "zfrp.t2.owner"}}' "$image" 2>/dev/null || true)
    if [[ $image_owner == "$commit" ]]; then timeout 30s docker image rm "$image" >/dev/null || rc=1; fi
    [[ $(cat "$artifact/.zfrp-t2-owner") == "$commit" ]] && rm -rf -- "$artifact"
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
# Do not block T2 suites while queued for a shared build lock. Once both
# build locks are acquired, claim the suite lock nonblocking; if it is busy,
# release shared locks before waiting for a chance to rejoin the queue.
[[ ! -L $root/.zfrp-t2-suite.lock ]] || exit 1
exec 7>>"$root/.zfrp-t2-suite.lock" 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
while :; do
  while ! flock -w 10800 9; do echo 'Root build lock wait expired; rejoining queue'; done
  while ! flock -w 10800 8; do echo 'Host build lock wait expired; rejoining queue'; done
  if flock -n 7; then break; fi
  flock -u 8; flock -u 9
  while ! flock -w 10800 7; do echo 'T2 suite lock wait expired; rejoining queue'; done
  flock -u 7
done
# Outer timeout bounds the entire locked build. Its EXIT trap removes named
# containers/builder even if Docker continues after its client is terminated.
export root src commit short artifact builder compiler extractor image
set +e
timeout --signal=TERM --kill-after=15s 1800s bash -Eeuo pipefail <<'BUILD'
docker buildx create --name "$builder" --driver docker-container --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
docker buildx build --builder "$builder" --load --label "zfrp.t2.owner=$commit" -t "$image" -f "$src/deploy/Dockerfile" "$src"
docker create --name "$extractor" --label "zfrp.t2.owner=$commit" "$image" >/dev/null
docker cp "$extractor:/usr/local/bin/zfrp" "$artifact/zfrp"
docker rm "$extractor" >/dev/null
docker run --name "$compiler" --label "zfrp.t2.owner=$commit" --cpus 2 --memory 3g --memory-swap 3g \
  -v "$src:/src:ro" -v "$artifact:/out" -v zfrp-gocache:/cache -w /src/backend \
  -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 golang:1.27-alpine sh -euc '
    mkdir /out/tests
    go list -f "{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}" ./... > /out/packages
    while IFS= read -r pkg; do
      [ -n "$pkg" ] || continue
      name=$(printf "%s" "$pkg" | sed "s|/|_|g")
      echo "Compiling $pkg"
      go test -c -o "/out/tests/$name.test" "$pkg"
    done < /out/packages
  '
docker rm "$compiler" >/dev/null
printf '%s\n' "$commit" > "$artifact/COMPLETE"
BUILD
rc=$?
set -e
((rc == 0)) || exit "$rc"
flock -u 8; flock -u 9
echo "PASS: built image $image and agent/test executables for $commit"
