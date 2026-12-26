#!/usr/bin/env bash
# Exercise the real cleanup script with a fake Docker CLI; never contacts Docker.
set -Eeuo pipefail
script=${1:?path to build-server.sh}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir -p "$work/bin" "$work/root" "$work/src"
touch "$work/root/.zfrp-test-root"
export MOCK_STATE="$work/state" MOCK_COMMIT=1111111111111111111111111111111111111111
mkdir "$MOCK_STATE"
cat > "$work/bin/flock" <<'MOCK'
#!/usr/bin/env bash
exit 0
MOCK
cat > "$work/bin/docker" <<'MOCK'
#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> "$MOCK_STATE/calls"
case "${1:-} ${2:-}" in
  'image inspect'|'container inspect'|'buildx inspect') exit 1 ;;
  'inspect -f')
    case "$3" in
      *zfrp.t2.owner*) printf '%s\n' "$MOCK_COMMIT" ;;
      *zfrp.t2.run*) printf '%s\n' foreign ;;
    esac ;;
  'image rm'|'rm -f') echo foreign-resource-deleted >> "$MOCK_STATE/bad" ;;
  'buildx create')
    # Model a foreign builder claiming the chosen name after preflight.
    [[ $MOCK_MODE != conflict ]] || exit 1
    printf '%s\n' "$4" > "$MOCK_STATE/created" ;;
  'buildx build') exit 1 ;;
  'buildx rm')
    printf '%s\n' "$4" >> "$MOCK_STATE/removed"
    [[ $MOCK_MODE != remove_fail ]] || exit 1 ;;
  'pull -q') : ;;
  *) echo "unexpected Docker call: $*" >&2; exit 2 ;;
esac
MOCK
chmod +x "$work/bin/docker" "$work/bin/flock"
export PATH="$work/bin:$PATH"
# Existing same-commit artifact must not be modified or removed.
mkdir "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT"
echo foreign > "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT/sentinel"
export MOCK_MODE=existing
if timeout 30s bash "$script" "$work/root" "$work/src" "$MOCK_COMMIT"; then echo 'expected pre-existing artifact rejection' >&2; exit 1; fi
[[ $(cat "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT/sentinel") == foreign ]]
[[ ! -e "$MOCK_STATE/calls" ]]
rm -rf -- "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT"
# Conflict after preflight: create fails and cleanup must not remove the builder
# or containers which happen to carry the same commit but another run label.
export MOCK_MODE=conflict
if timeout 30s bash "$script" "$work/root" "$work/src" "$MOCK_COMMIT"; then echo 'expected builder collision' >&2; exit 1; fi
[[ ! -e "$MOCK_STATE/removed" && ! -e "$MOCK_STATE/bad" ]]
[[ -f "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT/.builder-attempted" ]]
rm -rf -- "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT"
# Only a builder proven created by this invocation can be removed on failure.
export MOCK_MODE=owned
if timeout 30s bash "$script" "$work/root" "$work/src" "$MOCK_COMMIT"; then echo 'expected build failure' >&2; exit 1; fi
[[ $(cat "$MOCK_STATE/created") == "$(cat "$MOCK_STATE/removed")" ]]
[[ ! -e "$MOCK_STATE/bad" && ! -e "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT" ]]
rm -f "$MOCK_STATE/created" "$MOCK_STATE/removed"
# A failed builder removal must fail the run and retain ownership evidence.
export MOCK_MODE=remove_fail
if timeout 30s bash "$script" "$work/root" "$work/src" "$MOCK_COMMIT"; then echo 'expected builder removal failure' >&2; exit 1; fi
[[ -f "$work/root/zfrp-t2-artifacts-$MOCK_COMMIT/.builder-created" && ! -e "$MOCK_STATE/bad" ]]
echo 'PASS: pre-existing artifact, racing foreign builder/containers, owned builder, failed cleanup'
