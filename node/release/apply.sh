#!/bin/sh
# Writes origin and key.pub.pem into the installers and refreshes the copies
# that the server and the website embed (go:embed cannot leave a module).
set -eu
cd "$(dirname "$0")"
origin=$(cat origin)
printf '%s\n' "$origin" | grep -Eq '^https://[A-Za-z0-9./_:-]+[A-Za-z0-9]$' || { echo 'origin is not an https address' >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
openssl rsa -pubin -in key.pub.pem -pubout > "$work/pub"
mod=$(openssl rsa -pubin -in "$work/pub" -noout -modulus | sed 's/^Modulus=//')
[ "${#mod}" -eq 768 ] && openssl rsa -pubin -in "$work/pub" -text -noout | grep -Eq 'Exponent: 65537' || { echo 'Expected RSA-3072 and exponent 65537.' >&2; exit 1; }
cp "$work/pub" key.pub.pem
for name in install.sh install.ps1; do
    awk -v key="$work/pub" -v mod="$mod" -v origin="$origin" '
        /# MM_RELEASES$/ {sub(/\047[^\047]*\047 # MM_RELEASES$/, "\047" origin "\047 # MM_RELEASES")}
        /# MM_PINNED_MODULUS$/ {sub(/\047[^\047]*\047 # MM_PINNED_MODULUS$/, "\047" mod "\047 # MM_PINNED_MODULUS")}
        /^    cat .*MM_PINNED_KEY/ {print; while ((getline line < key)>0) print line; pinned=1; next}
        /^MM_PINNED_KEY$/ {pinned=0}
        !pinned' "../install/$name" > "$work/$name"
    cat "$work/$name" > "../install/$name"
    cp "$work/$name" ../../server/internal/account/mm-install/
    cp "$work/$name" ../../website/mm-install/
done
openssl pkey -pubin -in key.pub.pem -outform DER | openssl dgst -sha256
