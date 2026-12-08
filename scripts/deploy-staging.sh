#!/usr/bin/env bash
# Deploy a verified staging build to the staging control host.
#
# Usage: WERKT_STAGING_SSH=user@control-host scripts/deploy-staging.sh [RUN_ID]
#
# RUN_ID names a successful "Build staging release" workflow run; without it the
# newest successful run is used. The run must have been dispatched on main and
# built the commit main points at now. The artifact's checksum is verified here
# and again on the host, which installs it with install-werkt-release (automatic
# readiness rollback), smoke-tests it over loopback and runs the authenticated
# verify-werkt-staging canary. The SSH account needs sudo for those two helpers.
set -euo pipefail

: "${WERKT_STAGING_SSH:?set WERKT_STAGING_SSH to the staging control host (user@host)}"
workflow=build-staging.yml
repository=${WERKT_REPOSITORY:-$(gh repo view --json nameWithOwner --jq .nameWithOwner)}

if [[ $# -gt 1 ]]; then
  echo "usage: WERKT_STAGING_SSH=user@host $0 [RUN_ID]" >&2
  exit 2
fi
if [[ $# -eq 1 ]]; then
  run_id=$1
else
  run_id=$(gh run list --repo "$repository" --workflow "$workflow" --branch main \
    --status success --limit 1 --json databaseId --jq '.[0].databaseId // empty')
  if [[ -z $run_id ]]; then
    echo "no successful $workflow run on main; dispatch one first" >&2
    exit 1
  fi
fi
if [[ ! $run_id =~ ^[0-9]+$ ]]; then
  echo "RUN_ID must be a numeric workflow run id" >&2
  exit 2
fi

run=$(gh api "repos/$repository/actions/runs/$run_id" \
  --jq '[.path, .event, .head_branch, .status, .conclusion, .head_sha] | @tsv')
IFS=$'\t' read -r run_path run_event run_branch run_status run_conclusion run_sha <<<"$run"
if [[ $run_path != .github/workflows/$workflow || $run_event != workflow_dispatch ||
      $run_branch != main || $run_status != completed || $run_conclusion != success ]]; then
  echo "run $run_id is not a successful workflow_dispatch of $workflow on main" >&2
  echo "($run_path, $run_event, $run_branch, $run_status, $run_conclusion)" >&2
  exit 1
fi
main_sha=$(gh api "repos/$repository/commits/main" --jq .sha)
if [[ $run_sha != "$main_sha" ]]; then
  echo "run $run_id built $run_sha, but main is now $main_sha; dispatch a new build" >&2
  exit 1
fi

local_dir=$(mktemp -d)
trap 'rm -rf -- "$local_dir"' EXIT
gh run download "$run_id" --repo "$repository" --name "werkt-staging-$run_id" --dir "$local_dir/release"
commit=$(tr -d '\n' < "$local_dir/release/commit")
if [[ $commit != "$run_sha" ]]; then
  echo "artifact commit $commit does not match run commit $run_sha" >&2
  exit 1
fi
(cd "$local_dir/release" && shasum -a 256 -c werkt.sha256)

remote_dir=$(ssh "$WERKT_STAGING_SSH" 'mktemp -d')
if [[ ! $remote_dir =~ ^/[A-Za-z0-9._/-]+$ ]]; then
  echo "unexpected remote temporary directory: $remote_dir" >&2
  exit 1
fi
cleanup_remote() {
  # remote_dir is validated above as a plain absolute path.
  # shellcheck disable=SC2029
  ssh "$WERKT_STAGING_SSH" "rm -rf -- '$remote_dir'" || true
}
trap 'cleanup_remote; rm -rf -- "$local_dir"' EXIT

scp -q "$local_dir/release/werkt" "$local_dir/release/werkt.sha256" \
  "$local_dir/release/staging-smoke.sh" "$WERKT_STAGING_SSH:$remote_dir/"

# The remote script receives the directory and commit as positional arguments,
# both validated above, so nothing from the artifact is interpolated into it.
# shellcheck disable=SC2016
ssh "$WERKT_STAGING_SSH" bash -s -- "$remote_dir" "$commit" <<'REMOTE'
set -euo pipefail
release_dir=$1
commit=$2
cd "$release_dir"
sha256sum --check werkt.sha256
# scp does not carry the artifact's executable bit reliably.
chmod 0755 werkt staging-smoke.sh
sudo /usr/local/sbin/install-werkt-release "$release_dir/werkt" "$commit"
WERKT_STAGING_URL=http://127.0.0.1:8080 \
  WERKT_EXPECTED_ENVIRONMENT=staging \
  WERKT_EXPECTED_INSTANCE=staging-control \
  WERKT_EXPECTED_COMMIT=$commit \
  ./staging-smoke.sh
sudo /usr/local/sbin/verify-werkt-staging "$commit"
REMOTE

echo "deployed Werkt staging release $commit from run $run_id"
