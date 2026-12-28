#!/usr/bin/env bash
# Hosted sync two-machine smoke (COR-2032): a fact remembered on checkout A
# must appear in `recall` on checkout B after a Git push on checkout A.
#
# The checkouts share a disposable Git remote but use separate plugin data,
# state, config and cache directories. Auth is the host CLI's own:
# the plugin shells `entire auth token`, which prints ENTIRE_TOKEN verbatim
# when set, else the active context's login. To target a non-active context
# (e.g. staging), set AUTH_CONTEXT and the script exports ENTIRE_TOKEN from it.
#
# Usage:
#   REPO_ID=01M2Q9WATHXVM46CD8Y4D3AX8W \
#   API_URL=https://<cell>.api.example.com/api/v1 \
#   AUTH_CONTEXT=us.auth.partial.to \
#   scripts/hosted-sync-smoke.sh
set -euo pipefail

REPO_ID=${REPO_ID:?set REPO_ID (region-local repo ULID)}
API_URL=${API_URL:?set API_URL (cell base URL, e.g. https://<cell>.api.example.com/api/v1)}
if [ -n "${AUTH_CONTEXT:-}" ]; then
  ENTIRE_TOKEN=$(entire auth token --context "$AUTH_CONTEXT" | awk 'NF {line=$0} END {print line}')
elif [ -z "${ENTIRE_TOKEN:-}" ]; then
  ENTIRE_TOKEN=$(entire auth token | awk 'NF {line=$0} END {print line}')
fi
export ENTIRE_TOKEN

root=$(git rev-parse --show-toplevel)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

echo "==> building entire-brain"
bin="$work/entire-brain"
(cd "$root" && go build -o "$bin" ./cmd/entire-brain)

devcheck="$work/devcheck"
(cd "$root" && go build -o "$devcheck" ./tools/devcheck)

machine() {
  local dir="$work/$1"
  shift
  (cd "$dir/repo" && env \
    ENTIRE_PLUGIN_DATA_DIR="$dir/data" \
    ENTIRE_PLUGIN_STATE_DIR="$dir/state" \
    ENTIRE_PLUGIN_CONFIG_DIR="$dir/config" \
    ENTIRE_PLUGIN_CACHE_DIR="$dir/cache" \
    ENTIRE_REPO_ROOT="$dir/repo" \
    "$@")
}

# Only the memory goes to staging. Git pushes stay in this disposable origin.
git init -q --bare --initial-branch=main "$work/remote.git"
git init -q --initial-branch=main "$work/a/repo"
machine a git remote add origin "$work/remote.git"
machine a git -c user.name=Smoke -c user.email=smoke@example.invalid -c commit.gpgsign=false \
  commit -qm "Create smoke fixture" --allow-empty

key="smoke$(date +%s)$RANDOM"
fact="$key: the two-machine loop works"
connect_args=(--repo-id "$REPO_ID" --api-url "$API_URL")

remote_has_fact() {
  "$devcheck" remote-fact "$API_URL" "$REPO_ID" main "$fact" 2>"$work/feed.err"
}

machine a "$bin" connect "${connect_args[@]}"
machine a "$bin" remember "$fact" --path project.testing.smoke --agent none
if remote_has_fact; then
  echo "FAIL: memory reached the hosted feed before the push" >&2
  exit 1
fi
grep -Fxq "fact not found in the hosted store" "$work/feed.err" ||
  { cat "$work/feed.err" >&2; exit 1; }
machine a git push -q origin main

# The pre-push hook runs asynchronously. Do not mask a missing upload by
# running connect or memories sync again on A.
for attempt in {1..30}; do
  if remote_has_fact; then
    break
  fi
  if [ "$attempt" -eq 30 ]; then
    cat "$work/feed.err" >&2
    echo "FAIL: the pushed memory never reached the hosted feed" >&2
    exit 1
  fi
  sleep 2
done

git clone -q "$work/remote.git" "$work/b/repo"
machine b "$bin" connect "${connect_args[@]}"
machine b "$bin" recall "$key" --json | "$devcheck" json-contains "$fact" ||
  { echo "FAIL: fact not found on machine B" >&2; exit 1; }
echo "PASS: Git push on A published the memory and B recalled it"
