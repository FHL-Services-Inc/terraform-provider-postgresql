#!/usr/bin/env bash
#
# Split the tests of the postgresql package into deterministic shards for CI.
#
#   scripts/test-shard.sh list                  all tests, sorted (one per line)
#   scripts/test-shard.sh tests  <index> <total> tests of one shard (0-based index)
#   scripts/test-shard.sh regex  <index> <total> a `go test -run` regex for one shard
#   scripts/test-shard.sh verify <total>         check that the shards cover every test
#   scripts/test-shard.sh durations <log>...     durations file from `go test -v` output
#
# Tests are balanced by their duration in $DURATIONS (tests/acc_durations.tsv:
# name, mean seconds per run, serial or parallel). The serial tests and the
# parallel ones (t.Parallel) are dealt separately, longest first, each to the
# shard with the least of that kind so far: a shard runs its serial tests one
# after the other, then its parallel ones together. A test missing from the
# file counts as a 1 s parallel test. Shard membership only depends on the set
# of test names and on the file.
#
# `verify` fails when a test would be run by no shard or by more than one, and
# when a shard's regex does not select exactly the tests assigned to it
# (checked with `go test -list`, which matches names the same way as `-run`).
#
# TEST_BINARY, if set, is a test binary of $PKG (`go test -c`) to list the
# tests with, instead of compiling them.
#
# To refresh the durations from a CI run (any `go test -v` output works):
#   gh run view <run id> --log > run.log
#   scripts/test-shard.sh durations run.log > tests/acc_durations.tsv
set -euo pipefail

PKG=${PKG:-./postgresql/}
DURATIONS=${DURATIONS:-$(dirname "$0")/../tests/acc_durations.tsv}
export LC_ALL=C

list_matching() {
	# Only top-level Test/Fuzz/Example functions are selected by -run.
	if [[ -n "${TEST_BINARY:-}" ]]; then
		"$TEST_BINARY" -test.list "$1"
	else
		go test -list "$1" "$PKG"
	fi | grep -E '^(Test|Fuzz|Example)' | sort
}

all_tests() {
	if [[ -z "${_ALL_TESTS:-}" ]]; then
		_ALL_TESTS=$(list_matching '.*')
		if [[ -z "$_ALL_TESTS" ]]; then
			echo "no tests found in $PKG" >&2
			exit 1
		fi
	fi
	printf '%s\n' "$_ALL_TESTS"
}

check_shard_args() {
	local index=$1 total=$2
	if ! [[ "$index" =~ ^[0-9]+$ && "$total" =~ ^[1-9][0-9]*$ ]] || ((index >= total)); then
		echo "invalid shard $index/$total" >&2
		exit 2
	fi
}

shard_tests() {
	local index=$1 total=$2
	all_tests |
		awk -v durations="$DURATIONS" 'BEGIN {
			FS = "\t"; OFS = "\t"
			while ((getline line < durations) > 0) {
				if (line ~ /^#/ || line == "") continue
				split(line, f, "\t"); sec[f[1]] = f[2]; mode[f[1]] = f[3]
			}
		}
		{ print (($1 in mode) ? mode[$1] : "parallel"), (($1 in sec) ? sec[$1] : 1), $1 }' |
		sort -t "$(printf '\t')" -k1,1 -k2,2gr -k3,3 |
		awk -F '\t' -v i="$index" -v n="$total" '{
			best = 0
			for (s = 1; s < n; s++) if (load[$1, s] + 0 < load[$1, best] + 0) best = s
			load[$1, best] += $2
			if (best == i) print $3
		}' |
		sort
}

shard_regex() {
	local tests
	tests=$(shard_tests "$1" "$2")
	if [[ -z "$tests" ]]; then
		echo "shard $1/$2 is empty" >&2
		exit 1
	fi
	printf '^(%s)$\n' "$(printf '%s\n' "$tests" | paste -sd '|' -)"
}

verify() {
	local total=$1 i assigned selected union
	check_shard_args 0 "$total"
	union=""
	for ((i = 0; i < total; i++)); do
		assigned=$(shard_tests "$i" "$total")
		selected=$(list_matching "$(shard_regex "$i" "$total")")
		if [[ "$assigned" != "$selected" ]]; then
			echo "shard $i/$total: regex selects a different set of tests than assigned" >&2
			diff <(printf '%s\n' "$assigned") <(printf '%s\n' "$selected") >&2 || true
			exit 1
		fi
		echo "shard $i/$total: $(printf '%s\n' "$assigned" | wc -l | tr -d ' ') tests"
		union+="$assigned"$'\n'
	done
	union=$(printf '%s' "$union" | sort)
	if [[ "$union" != "$(all_tests)" ]]; then
		echo "the union of the shards differs from the full test list:" >&2
		diff <(all_tests) <(printf '%s\n' "$union") >&2 || true
		exit 1
	fi
	echo "OK: $(all_tests | wc -l | tr -d ' ') tests, each in exactly one of $total shards"
}

# Mean duration of every top-level test in `go test -v` output, and whether it
# ran in parallel (=== PAUSE). Lines may carry a prefix (GitHub Actions logs).
durations() {
	echo "# Mean duration in seconds of one run of each acceptance test, and how it"
	echo "# runs. Used by scripts/test-shard.sh to balance the CI shards; refresh it"
	echo "# with \`scripts/test-shard.sh durations\` (see the header of that script)."
	cat "$@" | awk '
		match($0, /=== PAUSE Test[^ \/]+$/) { par[substr($0, RSTART + 10)] = 1; next }
		match($0, /--- (PASS|FAIL|SKIP): Test[^ \/]+ \([0-9.]+s\)/) {
			split(substr($0, RSTART, RLENGTH), f, " ")
			name = f[3]; d = f[4]; gsub(/[()s]/, "", d)
			sum[name] += d; n[name]++
		}
		END {
			for (t in n) printf "%s\t%.2f\t%s\n", t, sum[t] / n[t], (t in par) ? "parallel" : "serial"
		}' |
		sort
}

cmd=${1:-}
case "$cmd" in
list | tests | regex | verify) _ALL_TESTS=$(all_tests) ;;
esac
case "$cmd" in
list) all_tests ;;
tests)
	check_shard_args "${2:-}" "${3:-}"
	shard_tests "$2" "$3"
	;;
regex)
	check_shard_args "${2:-}" "${3:-}"
	shard_regex "$2" "$3"
	;;
verify) verify "${2:-}" ;;
durations)
	shift
	durations "$@"
	;;
*)
	sed -n '3,9p' "$0" >&2
	exit 2
	;;
esac
