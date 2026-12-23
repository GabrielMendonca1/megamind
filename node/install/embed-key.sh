#!/bin/sh
# Provision from an operator-supplied PUBLIC key; never pass a private key.
set -eu
cd "$(dirname "$0")"
[ "$#" -eq 1 ] || { echo 'usage: embed-key.sh public.pem' >&2; exit 2; }
pub=$(mktemp)
trap 'rm -f "$pub" "$pub.sh" "$pub.ps1"' EXIT
openssl rsa -pubin -in "$1" -pubout > "$pub"
mod=$(openssl rsa -pubin -in "$pub" -noout -modulus | sed 's/^Modulus=//')
[ "${#mod}" -eq 768 ] && openssl rsa -pubin -in "$pub" -text -noout | grep -Eq 'Exponent: 65537' || { echo 'Expected RSA-3072 and exponent 65537.' >&2; exit 1; }
awk -v key="$pub" '/^    cat .*MM_PINNED_KEY/ {print; while ((getline line < key)>0) print line; close(key); pinned=1; next} /^MM_PINNED_KEY$/ {pinned=0} !pinned' install.sh > "$pub.sh"
awk -v mod="$mod" '/# MM_PINNED_MODULUS/ {printf "    $modulusHex = %c%s%c # MM_PINNED_MODULUS\n",39,mod,39;next} {print}' install.ps1 > "$pub.ps1"
cp "$pub" mm-release.pub.pem
cp "$pub" ../internal/update/mm-release.pub.pem # compiled into mm for self-update
cat "$pub.sh" > install.sh
cat "$pub.ps1" > install.ps1
cp install.sh install.ps1 ../../server/internal/account/mm-install/
cp install.sh install.ps1 ../../website/mm-install/
openssl pkey -pubin -in "$pub" -outform DER | openssl dgst -sha256
