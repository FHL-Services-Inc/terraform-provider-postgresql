#!/bin/bash
#
# Run the acceptance tests in every profile: superuser and rds (a
# non-superuser like on RDS). Each profile gets a PostgreSQL container of its
# own (compose project tfacc-<profile>, its own port), and the profiles run at
# the same time. The output of each profile is written to a file and printed
# when it is done.
#
# Settings (environment):
#   PGVERSION         server version of the test image (tests/build)
#   TEST_RUN          selects the tests, like `go test -run` (CI uses it to
#                     run one shard)
#   TEST_PARALLEL     like `go test -parallel` (default: GOMAXPROCS)
#   TESTACC_PROFILES  profiles to run (default "superuser rds")
#   TESTACC_LOG_DIR   where the output of each profile goes (default: a
#                     temporary directory)
#   TEST_BINARY       a test binary of ./postgresql (go test -c) to run
#                     instead of compiling one (CI compiles it while the test
#                     image builds)
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

profiles=${TESTACC_PROFILES:-superuser rds}
log_dir=${TESTACC_LOG_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/testacc.XXXXXX")}
mkdir -p "$log_dir"

log() {
  echo "####################"
  echo "## ->  $1 "
  echo "####################"
}

run_profile() {
  local profile=$1
  # The setup and cleanup scripts, the switch_* scripts and the compose file
  # read these.
  export TESTACC_PORT=$2 COMPOSE_PROJECT_NAME="tfacc-$profile"

  log "setup ($profile, port $TESTACC_PORT)"
  if ! tests/testacc_setup.sh; then
    tests/testacc_cleanup.sh
    return 1
  fi
  # shellcheck source=/dev/null
  source "tests/switch_$profile.sh"

  log "run ($profile)"
  local args=(-test.count=1 -test.v -test.paniconexit0 -test.timeout=120m)
  if [ -n "${TEST_RUN:-}" ]; then
    args+=("-test.run=$TEST_RUN")
  fi
  if [ -n "${TEST_PARALLEL:-}" ]; then
    args+=("-test.parallel=$TEST_PARALLEL")
  fi
  # Like go test, run the binary in the package directory.
  (cd postgresql && "$test_binary" "${args[@]}")
  local rc=$?

  log "cleanup ($profile)"
  tests/testacc_cleanup.sh
  return $rc
}

# Build the image once, before the compose projects start: they would both
# build it otherwise. CI loads it beforehand.
image="tests-postgres:${PGVERSION:-latest}"
if ! docker image inspect "$image" >/dev/null 2>&1; then
  log "build $image"
  docker compose -f tests/docker-compose.yml build || exit 1
fi
# Compile the tests once, for both profiles.
test_binary=${TEST_BINARY:-}
if [ -z "$test_binary" ]; then
  test_binary="$log_dir/postgresql.test"
  log "compile $test_binary"
  go test -c -o "$test_binary" ./postgresql || exit 1
fi
case "$test_binary" in
/*) ;;
*) test_binary="$PWD/$test_binary" ;;
esac

port=25432
pids=()
for profile in $profiles; do
  run_profile "$profile" "$port" >"$log_dir/$profile.log" 2>&1 &
  pids+=($!)
  echo "testacc: $profile on port $port, output in $log_dir/$profile.log"
  port=$((port + 1))
done

rc=0
failed=()
i=0
for profile in $profiles; do
  if ! wait "${pids[$i]}"; then
    rc=1
    failed+=("$profile")
  fi
  cat "$log_dir/$profile.log"
  i=$((i + 1))
done

if [ "$rc" -ne 0 ]; then
  for profile in "${failed[@]}"; do
    echo
    echo "testacc: $profile failed:"
    grep -E -e '^\s*--- FAIL' -e '^(FAIL|panic:)' "$log_dir/$profile.log" || true
  done
fi
exit "$rc"
