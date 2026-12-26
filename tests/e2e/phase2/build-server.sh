#!/usr/bin/env bash
# Only compilation and image construction run under the shared build locks.
set -Eeuo pipefail
root=$1 src=$2 commit=$3
[[ $commit =~ ^[0-9a-f]{40}$ && -f $root/.zfrp-test-root && ! -L $root/.build.lock ]] || exit 2
image_only=${ZFRP_T2_IMAGE_ONLY:-0}
[[ $image_only == 0 || $image_only == 1 ]] || exit 2
short=${commit:0:12}
run=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
[[ $run =~ ^[0-9a-f]{32}$ ]] || exit 2
artifact="$root/zfrp-t2-artifacts-$commit"
builder="zfrp-t2-builder-$short-$run"
compiler="zfrp-t2-compiler-$short-$run"
extractor="zfrp-t2-extract-$short-$run"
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
printf '%s\n' "$run" >"$artifact/.zfrp-t2-run"
cleanup() {
  rc=$?
  trap - EXIT HUP INT TERM
  for name in "$compiler" "$extractor"; do
    owner=$(timeout 10s docker inspect -f '{{index .Config.Labels "zfrp.t2.owner"}}' "$name" 2>/dev/null || true)
    resource_run=$(timeout 10s docker inspect -f '{{index .Config.Labels "zfrp.t2.run"}}' "$name" 2>/dev/null || true)
    if [[ $owner == "$commit" && $resource_run == "$run" ]]; then timeout 30s docker rm -f "$name" >/dev/null || rc=1; fi
  done
  builder_cleanup_failed=0
  if [[ -f $artifact/.builder-created && $(cat "$artifact/.builder-created") == "$run" ]]; then
    if ! timeout 60s docker buildx rm -f "$builder" >/dev/null; then
      echo "Builder cleanup failed: $builder" >&2; builder_cleanup_failed=1; rc=1
    fi
  elif [[ -f $artifact/.builder-attempted ]]; then
    echo "Builder creation outcome unconfirmed; not deleting $builder" >&2
    builder_cleanup_failed=1; rc=1
  fi
  if (( rc != 0 )); then
    image_owner=$(timeout 10s docker image inspect -f '{{index .Config.Labels "zfrp.t2.owner"}}' "$image" 2>/dev/null || true)
    image_run=$(timeout 10s docker image inspect -f '{{index .Config.Labels "zfrp.t2.run"}}' "$image" 2>/dev/null || true)
    if [[ $image_owner == "$commit" && $image_run == "$run" ]]; then timeout 30s docker image rm "$image" >/dev/null || rc=1; fi
    if (( builder_cleanup_failed == 0 )) && [[ $(cat "$artifact/.zfrp-t2-owner") == "$commit" && $(cat "$artifact/.zfrp-t2-run") == "$run" ]]; then rm -rf -- "$artifact"; fi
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
export root src commit short run artifact builder compiler extractor image image_only
set +e
timeout --signal=TERM --kill-after=15s 1800s bash -Eeuo pipefail <<'BUILD'
printf '%s\n' "$run" > "$artifact/.builder-attempted"
docker buildx create --name "$builder" --driver docker-container --driver-opt memory=1g --driver-opt memory-swap=1g --driver-opt cpu-period=100000 --driver-opt cpu-quota=75000 >/dev/null
printf '%s\n' "$run" > "$artifact/.builder-created"
docker buildx build --builder "$builder" --load --label "zfrp.t2.owner=$commit" --label "zfrp.t2.run=$run" -t "$image" -f "$src/deploy/Dockerfile" "$src"
# Release the build worker before starting any compiler container: resource
# ceilings apply to the aggregate, including idle builder containers.
docker buildx rm -f "$builder" >/dev/null
rm -f -- "$artifact/.builder-created" "$artifact/.builder-attempted"
if [[ $image_only == 1 ]]; then
  printf '%s\n' "$commit" > "$artifact/IMAGE_ONLY"
  printf '%s\n' "$commit" > "$artifact/COMPLETE"
  exit 0
fi
docker create --name "$extractor" --label "zfrp.t2.owner=$commit" --label "zfrp.t2.run=$run" "$image" >/dev/null
docker cp "$extractor:/usr/local/bin/zfrp" "$artifact/zfrp"
docker rm "$extractor" >/dev/null
docker run --name "$compiler" --label "zfrp.t2.owner=$commit" --label "zfrp.t2.run=$run" --cpus .75 --memory 1g --memory-swap 1g -e GOMAXPROCS=1 -e GOFLAGS=-p=1 \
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
if [[ $image_only == 1 ]]; then
  echo "PASS: built image only $image for $commit"
else
  echo "PASS: built image $image and agent/test executables for $commit"
fi
