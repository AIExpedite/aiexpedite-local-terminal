#!/usr/bin/env bash
# signing-runner-alert.sh — keeps one open GitHub issue while the signing
# runner is offline.
#
#   signing-runner-alert.sh STATUS
#
# STATUS is the exit code of check-signing-runner.sh: 0 closes the open issue,
# 1 opens one when none is open, so a long outage alerts once. Anything else
# means the runner's state is unknown: the issue is left alone and the script
# fails.
#
# Environment:
#   GH_TOKEN               a token that may write issues (GITHUB_TOKEN can)
#   GITHUB_REPOSITORY      owner/repo
#   RUNNER_DETAIL          what the check said, quoted in the issue
#   SIGNING_RUNNER_OWNER   the login to assign. Unset or refused, the issue is
#                          opened unassigned with a warning.
#
# The repository is public and so is the issue: it holds only what the public
# run pages already show.
set -euo pipefail

status="${1:-}"
label="signing-runner-offline"
repo="$GITHUB_REPOSITORY"
owner="${SIGNING_RUNNER_OWNER:-}"

case "$status" in
  0 | 1) ;;
  *)
    echo "::error title=Signing runner watch::The runner's state is unknown (check result '$status'), so its alert was left as it is."
    exit 1
    ;;
esac

open=$(gh issue list --repo "$repo" --label "$label" --state open --json number --jq '.[].number')

if [ "$status" = "0" ]; then
  for number in $open; do
    gh issue close "$number" --repo "$repo" --comment "The signing runner is online again. If a beta release failed meanwhile, choose **Re-run failed jobs** on the newest release-nonprod run."
  done
  exit 0
fi

if [ -n "$open" ]; then
  echo "Already reported in issue $(echo "$open" | paste -sd ' ' -)"
  exit 0
fi

# --force updates the label when it is already there.
gh label create "$label" --repo "$repo" --force --color B60205 \
  --description "The Windows signing runner is offline (opened and closed by signing-runner-watch)"

body="${RUNNER_DETAIL:-The Windows signing runner is offline.}

While it is offline, release-nonprod publishes dev and stg but not beta, and release-prod waits for the runner.

To bring it back:

1. Sign in to Windows on the signing computer, with the YubiKey plugged in. The runner starts by itself at sign-in.
2. If it does not, follow \"Bring the signing runner back\" in [WINDOWS_CODE_SIGNING.md](https://github.com/$repo/blob/main/WINDOWS_CODE_SIGNING.md).
3. Choose **Re-run failed jobs** on the newest release-nonprod run, and enter the PIN.

This issue closes by itself once the runner is online."

# Assigned in a second step, so a login that GitHub refuses cannot cost the alert.
url=$(gh issue create --repo "$repo" --label "$label" \
  --title "The Windows signing runner is offline" --body "$body")
echo "Opened $url"

if [ -z "$owner" ]; then
  echo "::warning title=Signing runner watch::The repository variable SIGNING_RUNNER_OWNER is not set, so $url has no assignee."
elif ! gh issue edit "$url" --add-assignee "$owner"; then
  echo "::warning title=Signing runner watch::$url could not be assigned to '$owner'. Check the repository variable SIGNING_RUNNER_OWNER."
fi
