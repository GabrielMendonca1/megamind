#!/usr/bin/env bash
# No host changes or downloads. Exercise the root boundary inside a disposable Ubuntu.
set -euo pipefail
docker run --rm --pull never --network none -i -v "$(cd "$(dirname "$0")" && pwd)/hive.sh:/tmp/hive.sh:ro" ubuntu:24.04 bash -se <<'TEST'
set -euo pipefail
user=megamind-hive
home=/home/$user
mkdir -p /run/systemd/system /etc/apparmor.d /usr/local/bin
cd /usr/local/bin
for cmd in apt-get systemctl apparmor_parser dpkg-query; do ln -s /bin/true "$cmd"; done
# Do not actually remove system packages in this test.
cat >dpkg <<'SH'
#!/bin/bash
if [[ $1 != --remove ]]; then exec /usr/bin/dpkg "$@"; fi
SH
cat >curl <<'SH'
#!/bin/bash
set -eu
[[ $(id -un) == megamind-hive && $MEGAMIND_VAULT == file && $MEGAMIND_DESK == off ]]
case ${!#} in
    */wacli/*) cp /tmp/wa.tar.gz wa.tar.gz;;
    */agent/*) echo 'test "$(id -u)" != 0 && touch "$HOME/.local/bin/agent"' >agent.sh;;
    */megamind/*) echo 'test "$(id -u)" != 0 && touch "$HOME/.local/bin/mm"' >mm.sh;;
esac
SH
cat >loginctl <<'SH'
#!/bin/bash
case "$1" in
    enable-linger) touch "/run/linger-$2";;
    disable-linger) rm -f "/run/linger-$2";;
esac
SH
chmod +x curl dpkg loginctl
reject() { if bash /tmp/hive.sh "$@"; then echo "accepted $*"; exit 1; fi; }
reject --memory $'2G\nExecStart=bad'
reject --cpu 0%
reject --check
# A different archive must fail before even extracting wacli.
echo '#!/bin/sh' >wacli
tar -czf /tmp/wa.tar.gz ./wacli
reject
[[ ! -e $home/.local/bin/wacli && ! -e $home/.local/bin/agent ]]
[[ $(stat -c %a "$home") == 700 && $(id -Gn "$user") == "$user" ]]
# Pin our fixture archive in a disposable copy, not in the installer.
sed -E "s/sha=[a-f0-9]{64}/sha=$(sha256sum /tmp/wa.tar.gz | cut -d' ' -f1)/" /tmp/hive.sh >/tmp/test.sh
for group in docker sudo; do
    getent group "$group" || groupadd "$group"
    usermod -aG "$group" "$user"
    if bash /tmp/test.sh; then echo "allowed $group membership"; exit 1; fi
    gpasswd -d "$user" "$group"
done
for pass in 1 2; do bash /tmp/test.sh --cpu 225% --memory 4G; done
[[ -e /run/linger-$user && -x $home/.local/bin/wacli && -f $home/.local/bin/agent && -f $home/.local/bin/mm ]]
[[ $(grep -cx '# Megamind hive' "$home/.profile") == 1 ]]
drop=$home/.config/systemd/user/megamind-mm.service.d/hive.conf
for line in CPUQuota=225% MemoryMax=4G MEGAMIND_VAULT=file MEGAMIND_DESK=off; do grep -q "$line" "$drop"; done
grep -Fq "$home/.local/bin/mm flags=(unconfined)" /etc/apparmor.d/$user
grep -q 'userns,' /etc/apparmor.d/$user
touch "$home/keep"
bash /tmp/test.sh --remove
[[ ! -e /run/linger-$user && -f $home/keep && ! -e $drop && ! -e /etc/apparmor.d/$user && ! -e $home/.local/bin/mm ]]
if id "$user"; then exit 1; fi
TEST
