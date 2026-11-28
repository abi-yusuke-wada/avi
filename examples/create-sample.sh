#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    printf 'Usage: sh examples/create-sample.sh NEW_DIRECTORY\n' >&2
    exit 2
fi

sample_dir=$(CDPATH= cd -- "$(dirname -- "$0")/sample" && pwd -P)
target=$1

unset GIT_DIR GIT_WORK_TREE GIT_INDEX_FILE GIT_COMMON_DIR
unset GIT_OBJECT_DIRECTORY GIT_ALTERNATE_OBJECT_DIRECTORIES
unset GIT_CONFIG_COUNT GIT_CONFIG_PARAMETERS
export GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null

mkdir -- "$target"
cp -- "$sample_dir/shipping.sh" "$sample_dir/test.sh" "$target/"
git -C "$target" -c init.templateDir= init --quiet --initial-branch=main
git -C "$target" add -- shipping.sh test.sh
git -C "$target" \
    -c core.hooksPath=/dev/null \
    -c user.name='Avi Sample' \
    -c user.email=avi-sample@example.invalid \
    -c commit.gpgSign=false \
    commit --quiet -m 'Add sample shipping fee calculation'
git -C "$target" rev-parse HEAD
