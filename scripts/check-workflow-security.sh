#!/usr/bin/env bash
set -euo pipefail

repo=${1:-$(git rev-parse --show-toplevel)}
workflows=$repo/.github/workflows
failed=false

while IFS= read -r match; do
  if [[ $match =~ ^([^:]+):([0-9]+):(.*uses:[[:space:]]*([^[:space:]#]+)) ]]; then
    file=${BASH_REMATCH[1]#"$repo"/}
    line=${BASH_REMATCH[2]}
    action=${BASH_REMATCH[4]}
    if [[ $action == ./* || $action == docker://* ]]; then
      continue
    fi
    # An action is owner/repo@sha; a reusable workflow names its file in
    # between, as owner/repo/.github/workflows/name.yml@sha.
    if [[ ! $action =~ ^[^/@[:space:]]+/[^/@[:space:]]+(/[^@[:space:]]+)?@[0-9a-f]{40}$ ]]; then
      echo "workflow-security: $file:$line does not pin $action to a full commit SHA" >&2
      failed=true
    fi
  fi
done < <(grep -Ern 'uses:[[:space:]]*[^[:space:]#]+' "$workflows")

# Every job runs on a GitHub-hosted runner. Staging is deployed by an operator
# from a verified build artifact (scripts/deploy-staging.sh), so no workflow
# may reach a self-hosted runner or the staging host.
while IFS= read -r file; do
  echo "workflow-security: self-hosted or staging runner referenced by ${file#"$repo"/}" >&2
  failed=true
done < <(grep -Erl '^[[:space:]]*(runs-on:.*|-[[:space:]]*)(self-hosted|staging-control)' "$workflows")

if grep -rq 'pull_request_target' "$workflows"; then
  echo "workflow-security: pull_request_target is forbidden in this public repository" >&2
  failed=true
fi

if "$failed"; then
  echo "workflow-security: FAILED" >&2
  exit 1
fi

echo "workflow-security: OK"
