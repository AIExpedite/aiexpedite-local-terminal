#!/usr/bin/env bash
# check-test-reports.sh — proves a CI job's JUnit reports exist and hold
# test cases before they are uploaded for the test optimization reader.
#
#   check-test-reports.sh [--tests LIST EVENTS] [[--events EVENTS] JUNIT ...]
#
# For every JUNIT: the file exists and holds at least one test case. gotestsum
# adds a case named TestMain, with a failure, to a package that failed with no
# failing test (a crash, an incomplete or refused run); no real test has that
# name (go test never lists TestMain), so it is not counted: a run that tested
# nothing still reads as empty.
#
# --events EVENTS names the go test -json event file the next JUNIT was
# converted from (the Windows shard runner's), and adds a conversion check:
# as many test cases as pass/fail/skip events with a Test field, and as many
# failures as fail events with one. testshards writes fields in a fixed order
# (tools/testshards/events.go), so a line match counts them.
#
# --tests LIST EVENTS checks a shard that ran go test over a list of tests
# (testshards -plan): every name in LIST, one per line, has a pass, fail or
# skip event in EVENTS. A listed test that never ran would otherwise be a gap
# no other job sees.
#
# Every problem is a ::warning:: annotation and a line in the job summary. The
# script exits 1 only when TESTS_PASSED=true: a green run with a missing or
# empty report is a CI defect; a red run already has its cause, and a broken
# report must not add a second, misleading one. It never decides the test
# verdict itself.
set -u

problems=0
summary="${GITHUB_STEP_SUMMARY:-/dev/null}"

problem() {
  echo "::warning title=Test report::$1: $2"
  echo "- Test report \`$1\`: $2" >>"$summary"
  problems=$((problems + 1))
}

# count_cases prints "<cases> <failures>" for a JUnit file, leaving out
# gotestsum's synthetic TestMain case. gotestsum writes one element per line.
count_cases() {
  awk '
    /<testcase[ >]/ {
      synthetic = ($0 ~ /name="TestMain"/)
      if (!synthetic) cases++
    }
    /<failure[ >]/ { if (!synthetic) failures++ }
    END { printf "%d %d\n", cases, failures }
  ' "$1"
}

# check_listed LIST EVENTS: every listed test has a result.
check_listed() {
  local list="$1" events="$2" listed missing count
  if [ ! -s "$list" ]; then
    problem "$events" "its test list $list is missing or empty"
    return
  fi
  if [ ! -f "$events" ]; then
    problem "$events" "missing, so no listed test has a result"
    return
  fi
  listed=$(sort -u "$list" | grep -c .)
  # The names in the list that no top-level result event carries.
  missing=$(sed -nE 's/.*"Action":"(pass|fail|skip)","Package":"[^"]*","Test":"([^"/]*)".*/\2/p' "$events" |
    LC_ALL=C sort -u | LC_ALL=C comm -13 - <(grep . "$list" | LC_ALL=C sort -u))
  if [ -z "$missing" ]; then
    echo "$events: all $listed listed tests have a result"
    return
  fi
  count=$(echo "$missing" | wc -l | tr -d ' ')
  problem "$events" "$count of $listed listed tests have no result, first: $(echo "$missing" | head -n 5 | paste -sd ' ' -)"
}

want_events=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --tests)
      check_listed "${2:-}" "${3:-}"
      shift "$(($# < 3 ? $# : 3))"
      continue
      ;;
    --events)
      want_events="${2:-}"
      shift "$(($# < 2 ? $# : 2))"
      continue
      ;;
  esac
  junit="$1"
  events="$want_events"
  want_events=""
  shift

  if [ ! -s "$junit" ]; then
    problem "$junit" "missing or empty"
    continue
  fi
  read -r cases failures < <(count_cases "$junit")
  echo "$junit: $cases test cases, $failures failed"
  if [ "$cases" -eq 0 ]; then
    problem "$junit" "holds no test case"
    continue
  fi
  if [ -n "$events" ]; then
    if [ ! -f "$events" ]; then
      problem "$junit" "its event file $events is missing"
      continue
    fi
    results=$(grep -cE '"Action":"(pass|fail|skip)","Package":"[^"]*","Test":"' "$events")
    failed=$(grep -cE '"Action":"fail","Package":"[^"]*","Test":"' "$events")
    if [ "$cases" -ne "$results" ]; then
      problem "$junit" "$cases test cases, but $events has $results test results"
    fi
    if [ "$failures" -ne "$failed" ]; then
      problem "$junit" "$failures failures, but $events has $failed failed tests"
    fi
  fi
done

if [ "$problems" -gt 0 ] && [ "${TESTS_PASSED:-false}" = "true" ]; then
  echo "::error title=Test report::$problems problem(s) with the test reports of a run whose tests passed"
  exit 1
fi
exit 0
