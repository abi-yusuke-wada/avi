#!/bin/sh
set -eu

if [ "$#" -gt 1 ]; then
    printf 'Usage: sh examples/demo.sh [ARTIFACT_DIRECTORY]\n' >&2
    exit 2
fi

script_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd -P)
artifact_parent=
if [ "$#" -eq 0 ]; then
    artifact_parent=$(mktemp -d "$(pwd -P)/avi-demo.XXXXXXXX")
    output_dir=$artifact_parent/artifacts
else
    output_dir=$1
fi
case $output_dir in
    /*) ;;
    *) output_dir=$(pwd -P)/$output_dir ;;
esac

sample_parent=$(mktemp -d)
avi_pid=
cleanup_demo() {
    rm -rf -- "$sample_parent"
    if [ -n "$artifact_parent" ]; then
        rmdir -- "$artifact_parent" 2>/dev/null || true
    fi
}
stop_demo() {
    if [ -n "$avi_pid" ]; then
        kill -TERM "$avi_pid" 2>/dev/null || true
        wait "$avi_pid" || true
    fi
    exit "$1"
}
trap cleanup_demo EXIT
trap 'stop_demo 130' INT
trap 'stop_demo 143' TERM

sample_dir=$sample_parent/shipping
base=$(sh "$script_dir/create-sample.sh" "$sample_dir")

cd -- "$script_dir/.."
go build -o "$sample_parent/avi" ./cmd/avi
"$sample_parent/avi" run \
    --repo "$sample_dir" \
    --commit "$base" \
    --prompt 'An order of 5000 cents or more qualifies for free shipping, but exactly 5000 cents currently returns a 500-cent fee. Fix shipping_fee. Keep the existing assertions. Add a new test-neighbors.sh containing assertions for 4999 and 5001 cents and source it from test.sh so the existing test command runs those assertions too.' \
    --timeout 5m \
    --out "$output_dir" \
    -- sh ./test.sh &
avi_pid=$!
wait "$avi_pid"
