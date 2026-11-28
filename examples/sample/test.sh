#!/bin/sh
set -eu

. ./shipping.sh

assert_fee() {
    total=$1
    expected=$2
    actual=$(shipping_fee "$total")
    if [ "$actual" != "$expected" ]; then
        printf 'shipping_fee(%s): expected %s, got %s\n' "$total" "$expected" "$actual" >&2
        exit 1
    fi
    printf 'PASS shipping_fee(%s) = %s\n' "$total" "$actual"
}

assert_fee 0 500
assert_fee 5000 0
