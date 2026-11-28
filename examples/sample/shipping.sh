shipping_fee() {
    if [ "$1" -gt 5000 ]; then
        printf '0\n'
    else
        printf '500\n'
    fi
}
