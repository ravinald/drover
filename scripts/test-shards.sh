#!/usr/bin/env bash
# test-shards.sh [go test flags...]
#
# Runs the module's tests with internal/cmd split across $TEST_SHARDS processes.
# Its tests share package-level state (TestMain points XDG_* and the working
# directory at temporaries), so t.Parallel inside one process is unsafe, while
# separate processes each get their own TestMain and temporaries. A test's shard
# comes from a hash of its name, so the -run pattern of every shard stays the
# same from run to run and go test's result cache still applies to each.
set -uo pipefail

# One shard per core, up to 12: past that, measured on a 20-core host, the
# shards slow each other down about as much as the extra split saves.
cores=$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 4)
shards=${TEST_SHARDS:-$(( cores < 12 ? cores : 12 ))}
heavy=github.com/ravinald/drover/internal/cmd
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT

rest=()
while IFS= read -r p; do rest+=("$p"); done < <(go list ./... | grep -vx "$heavy")
names=()
while IFS= read -r n; do names+=("$n"); done < <(go test -list '.*' "$heavy" | grep -E '^(Test|Example|Fuzz)')
if [ "${#names[@]}" -eq 0 ]; then
	echo "test-shards: go test -list found no tests in $heavy" >&2
	exit 1
fi

declare -a pattern
for n in "${names[@]}"; do
	i=$(( $(printf '%s' "$n" | cksum | cut -d' ' -f1) % shards ))
	pattern[i]+="${pattern[i]:+|}$n"
done

pids=()
go test "$@" "${rest[@]}" >"$out/rest" 2>&1 &
pids+=($!)
for i in $(seq 0 $((shards - 1))); do
	[ -n "${pattern[i]:-}" ] || continue
	go test "$@" -run "^(${pattern[i]})\$" "$heavy" >"$out/shard$i" 2>&1 &
	pids+=($!)
done

status=0
for p in "${pids[@]}"; do
	wait "$p" || status=1
done
cat "$out/rest"
for f in "$out"/shard*; do
	sed "s|^ok  	$heavy|ok  	$heavy [$(basename "$f")]|" "$f"
done
exit "$status"
