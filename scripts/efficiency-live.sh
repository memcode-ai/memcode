#!/bin/sh
# efficiency-live.sh — the live half of the efficiency audit (docs/EFFICIENCY_AUDIT.md).
#
# Runs each task RUNS times in each harness, each run in a fresh git worktree
# at the same base commit, and records per run: exit status, wall time, the
# task's test result, and the harness's own usage report:
#   memcode     sessions/<id>/usage.jsonl via tools/usagereport (exact, per request)
#   claude      `claude -p --output-format json` (usage + cost of the run)
#   codex       `codex exec --json` token_count events
#
# Multi-turn memcode runs (A/B of two builds on one workload) use
# scripts/bench-drive.py, which drives `memcode run --protocol stream-json`
# and returns the session's usage.jsonl records.
#
# Costs real subscription/API usage and takes hours. Nothing runs unless the
# harness is on PATH. Results land in $OUT (default /tmp/efficiency-live).
#
#   scripts/efficiency-live.sh [harness ...]      # default: memcode claude codex
#
# Models: MEMCODE_MODEL, CLAUDE_MODEL and CODEX_MODEL pick matched models.
# Cross-harness numbers are indicative only (different doctrine, tools and
# loops).
set -eu

REPO=$(cd "$(dirname "$0")/.." && pwd)
BASE=${BASE:-$(git -C "$REPO" rev-parse HEAD)}
RUNS=${RUNS:-3}
OUT=${OUT:-/tmp/efficiency-live}
HARNESSES=${*:-memcode claude codex}
mkdir -p "$OUT"

# The three tasks. Each has a prompt and a verification command run in the
# worktree afterwards.
task_prompt() {
	case $1 in
	ui-fix) echo "In internal/vxui, /context prints large token counts without units. Make the composition lines show k-suffixed counts (e.g. ~12.3k) and keep the existing test passing; add a test for the formatting." ;;
	feature) echo "Add a -since <duration> flag to tools/usagereport that limits -root analysis to sessions modified within that duration (e.g. -since 48h), with a test." ;;
	explore) echo "Without changing any files: explain how a model request's usage travels from the provider adapter to sessions/<id>/usage.jsonl, naming every function on the path." ;;
	esac
}
task_verify() {
	case $1 in
	ui-fix) echo "go test ./internal/vxui/ ./internal/agent/runtime/" ;;
	feature) echo "go test ./tools/usagereport/" ;;
	explore) echo "test -z \"\$(git status --porcelain)\"" ;;
	esac
}

run_one() { # harness task n
	h=$1 t=$2 n=$3
	wt="$OUT/wt-$h-$t-$n"
	log="$OUT/$h-$t-$n"
	git -C "$REPO" worktree add -f --detach "$wt" "$BASE" >/dev/null 2>&1
	prompt=$(task_prompt "$t")
	start=$(date +%s)
	status=0
	case $h in
	memcode) (cd "$wt" && memcode run --auto ${MEMCODE_MODEL:+--model "$MEMCODE_MODEL"} "$prompt") >"$log.out" 2>&1 || status=$? ;;
	claude) (cd "$wt" && claude -p --output-format json --permission-mode acceptEdits ${CLAUDE_MODEL:+--model "$CLAUDE_MODEL"} "$prompt") >"$log.json" 2>"$log.err" || status=$? ;;
	codex) (cd "$wt" && codex exec --json --full-auto ${CODEX_MODEL:+-m "$CODEX_MODEL"} "$prompt") >"$log.jsonl" 2>"$log.err" || status=$? ;;
	esac
	end=$(date +%s)
	verify=0
	(cd "$wt" && sh -c "$(task_verify "$t")") >"$log.verify" 2>&1 || verify=$?
	if [ "$h" = memcode ]; then
		(cd "$REPO" && go run ./tools/usagereport -root "$wt" -n 1 -json) >"$log.usage.json" 2>/dev/null || true
	fi
	printf '{"harness":"%s","task":"%s","run":%s,"exit":%s,"wall_s":%s,"verify_exit":%s}\n' \
		"$h" "$t" "$n" "$status" "$((end - start))" "$verify" >>"$OUT/runs.jsonl"
	git -C "$REPO" worktree remove --force "$wt" >/dev/null 2>&1 || true
}

for h in $HARNESSES; do
	if ! command -v "$h" >/dev/null 2>&1; then
		echo "skip $h: not on PATH" >&2
		continue
	fi
	for t in ui-fix feature explore; do
		n=1
		while [ "$n" -le "$RUNS" ]; do
			echo "$h $t run $n" >&2
			run_one "$h" "$t" "$n"
			n=$((n + 1))
		done
	done
done
echo "results: $OUT/runs.jsonl" >&2
