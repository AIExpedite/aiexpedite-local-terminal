#!/usr/bin/env bash
# check-signing-runner.sh — says whether a job for the Windows signing runner
# would be picked up now.
#
#   GH_TOKEN=... GITHUB_REPOSITORY=owner/repo check-signing-runner.sh
#
# Exit codes:
#   0  at least one runner with all the signing labels is online (busy counts:
#      the job then queues behind the one it is running)
#   1  none is online
#   2  the runner list could not be read, so nothing is known. Never treat this
#      as online: a job queued for a runner that is away waits 24 hours.
#
# Used by release-nonprod.yml before it queues the signed build and by
# signing-runner-watch.yml, so "online" has one definition. The result is an
# annotation, a line in the job summary and the step output `detail`.
#
# GH_TOKEN must be able to read the repository's runners (fine-grained token,
# "Administration: read"); the workflow's own GITHUB_TOKEN cannot.
set -uo pipefail

# The labels build-beta-windows runs on in release-nonprod.yml.
labels="self-hosted,Windows,X64,yubikey"
repo="${GITHUB_REPOSITORY:-}"

# finish CODE TITLE DETAIL reports the result on one line and exits. Any code
# but 0 is an error annotation.
finish() {
  local detail
  detail=$(printf '%s' "$3" | tr '\r\n' '  ')
  if [ "$1" -ne 0 ]; then
    echo "::error title=$2::$detail"
  else
    echo "$2: $detail"
  fi
  echo "**$2.** $detail" >>"${GITHUB_STEP_SUMMARY:-/dev/null}"
  echo "detail=$detail" >>"${GITHUB_OUTPUT:-/dev/null}"
  exit "$1"
}

unreadable() {
  finish 2 "Signing runner status unknown" "$1 See \"The status token\" in WINDOWS_CODE_SIGNING.md."
}

[ -n "$repo" ] || unreadable "GITHUB_REPOSITORY is not set."
[ -n "${GH_TOKEN:-}" ] || unreadable "The secret SIGNING_RUNNER_STATUS_TOKEN is not set."

errors=$(mktemp) || unreadable "No temporary file could be created."
trap 'rm -f "$errors"' EXIT

if ! pages=$(gh api --paginate "repos/$repo/actions/runners?per_page=100" 2>"$errors"); then
  unreadable "GitHub refused the runner list ($(head -n 1 "$errors")). The token SIGNING_RUNNER_STATUS_TOKEN may have expired or lack \"Administration: read\"."
fi

# One "<status> <name>" line for every runner with all the labels, which GitHub
# matches without regard to case. --paginate prints one object per page. An
# answer of any other shape is an error, not an empty list.
if ! runners=$(printf '%s' "$pages" | jq -rs --arg labels "$labels" '
  ($labels | ascii_downcase | split(",")) as $want
  | if length == 0 then error("empty answer") else . end
  | map(if (.runners | type) == "array" then .runners[] else error("no runner list") end)
  | .[]
  | select($want - [.labels[].name | ascii_downcase] == [])
  | "\(.status) \(.name)"
' 2>"$errors"); then
  unreadable "GitHub's runner list could not be understood ($(head -n 1 "$errors"))."
fi

online=$(printf '%s\n' "$runners" | sed -n 's/^online //p' | paste -sd ',' -)
if [ -n "$online" ]; then
  finish 0 "Signing runner online" "$online"
fi

if [ -n "$runners" ]; then
  known="Registered but offline: $(printf '%s\n' "$runners" | sed 's/^[^ ]* //' | paste -sd ',' -)."
else
  known="No runner with these labels is registered. GitHub removes one that stays offline for 14 days, so it has to be registered again."
fi
finish 1 "Signing runner offline" "No runner with the labels $labels is online, so nothing can be signed. $known See \"Bring the signing runner back\" in WINDOWS_CODE_SIGNING.md."
