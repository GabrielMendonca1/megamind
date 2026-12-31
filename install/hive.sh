#!/usr/bin/env bash
# Run as root on the company's Ubuntu VM. Nothing downloaded runs as root. The VM can have
# other work: this upgrades no package that is there and restarts no service but its own.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=l
fail() { echo "hive: $*" >&2; exit 1; }
usage='hive.sh [--cpu 400%] [--memory 8G] [--check | --remove]'
mode=install cpu='' memory=''
while (($#)); do
    case $1 in
        --cpu) cpu=${2:-}; [[ $cpu =~ ^[1-9][0-9]{0,5}%$ ]] || fail "$usage"; shift;;
        --memory) memory=${2:-}; [[ $memory =~ ^[1-9][0-9]{0,5}[MGT]$ ]] || fail "$usage"; shift;;
        --check|--remove) [[ $mode == install ]] || fail "$usage"; mode=${1#--};;
        --help|-h) echo "$usage"; exit 0;;
        *) fail "$usage";;
    esac
    shift
done
(( EUID == 0 )) || fail 'Run as root.'
# shellcheck source=/dev/null
. /etc/os-release
if [[ $ID != ubuntu ]] || ! dpkg --compare-versions "$VERSION_ID" ge 24.04; then fail 'Ubuntu 24.04 or newer required.'; fi
arch=$(dpkg --print-architecture)
# https://github.com/steipete/wacli/releases/download/v0.31.0/checksums.txt
case $arch in
    amd64) sha=fc6cda6e09caa11512effd121388ea5395c5d54a748c0798a4dbe4704a83260d;;
    arm64) sha=0ab1108db10bb32c0e4e2d92766e4914b99958c634c2baa0276531f1aad4ec23;;
    *) fail 'Use amd64 or arm64.';;
esac
user=megamind-hive
home=/home/$user
state=/var/lib/$user
profile=/etc/apparmor.d/$user
unit=megamind-mm.service
units=$home/.config/systemd/user
drop=$units/$unit.d/hive.conf
bin=$home/.local/bin
uid=$(id -u "$user" 2>/dev/null || true)

# Even on a repeat install, never follow a link in the user's files as root.
as_user() {
    runuser -u "$user" -- env -i HOME="$home" USER="$user" LOGNAME="$user" \
        PATH="$bin:$PATH" XDG_RUNTIME_DIR="/run/user/$uid" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$uid/bus" \
        MEGAMIND_VAULT=file MEGAMIND_DESK=off PI_ACCOUNTS_MIRROR=0 AGENT_CACHE_KEEPER=0 "$@"
}
service() { as_user systemctl --user "$@"; }
installed() { [[ $(dpkg-query -W -f='${db:Status-Status}' "$1" 2>/dev/null) == installed ]]; }
recent() { dpkg --compare-versions "$(uname -r)" ge 6.12; }
managed() {
    [[ -n $uid && $uid != 0 && -f $state/uid && $(<"$state/uid") == "$uid" && ! -L $home && -d $home &&
        $(getent passwd "$user" | cut -d: -f6) == "$home" && $(stat -c %u "$home") == "$uid" ]]
}
safe_groups() { [[ $(id -Gn "$user") == "$user" ]]; }
armor() {
    cat <<PROFILE
abi <abi/4.0>,
include <tunables/global>
profile $user $bin/mm flags=(unconfined) {
  userns,
}
PROFILE
}
settings() {
    cat <<UNIT
[Service]
CPUQuota=${cpu:-400%}
MemoryMax=${memory:-8G}
Environment=MEGAMIND_VAULT=file MEGAMIND_DESK=off
Environment=MEGAMIND_AGENT_COMMAND=agent "MEGAMIND_AGENT_ARGS=--mode rpc"
Environment=PI_ACCOUNTS_MIRROR=0 AGENT_CACHE_KEEPER=0
UNIT
}

if [[ $mode == check ]]; then
    echo 'Checking the hive computer (no changes).'
    missing=0
    need() { echo "Missing: $*"; missing=1; }
    recent || need 'Linux 6.12 or newer for the box (boot the HWE kernel)'
    for pkg in gh git apparmor dbus-user-session; do installed "$pkg" || need "$pkg"; done
    armor | cmp -s - "$profile" || need "AppArmor profile $profile"
    grep -q "^$user " /sys/kernel/security/apparmor/profiles 2>/dev/null || need 'loaded AppArmor profile'
    if managed; then
        safe_groups || need 'dedicated group only (no sudo or docker)'
        [[ $(stat -c %a "$home") == 700 ]] || need "$home mode 0700"
        [[ $(loginctl show-user "$user" -p Linger --value) == yes ]] || need 'linger'
        for tool in agent mm wacli; do as_user test -x "$bin/$tool" || need "$bin/$tool"; done
        grep -Eq '(^| )v?0\.31\.0( |$)' <<<"$(as_user wacli --version 2>&1)" || need 'wacli 0.31.0'
        as_user grep -q '/agent/extensions/agent/mm.ts' "$home/.agent/settings.json" || need 'Agent Megamind extension'
        config=$(as_user cat "$drop" 2>/dev/null || true)
        cpu=${cpu:-$(sed -n 's/^CPUQuota=\([1-9][0-9]*%\)$/\1/p' <<<"$config")}
        memory=${memory:-$(sed -n 's/^MemoryMax=\([1-9][0-9]*[MGT]\)$/\1/p' <<<"$config")}
        [[ $config == "$(settings)" ]] || need "$drop with limits and environment"
        if ! service is-enabled --quiet "$unit" || ! service is-active --quiet "$unit"; then need "enabled and running $unit"; fi
    else
        need "$user and its private home"
    fi
    (( missing )) || echo 'Ready. Check company accounts with mm hive connect.'
    exit "$missing"
fi

if [[ $mode == remove ]]; then
    echo "Stop and remove the hive service, tools, AppArmor profile, linger and user. Keep $home and its data."
    [[ -d $state ]] || exit 0
    if [[ -n $uid ]]; then
        managed || fail "Not the user this script created."
        if as_user test -f "$units/$unit"; then service disable --now "$unit"; fi
        as_user rm -f "$drop" "$units/$unit" "$bin/mm" "$bin/mm.previous" "$bin/agent" "$bin/wacli"
        as_user rm -rf "$home/.local/share/agent"
        if as_user test -f "$home/.profile"; then as_user sed -i '/^# Megamind hive$/,+1d' "$home/.profile"; fi
        loginctl disable-linger "$user"
        # Leave no login with access to the old home if the uid is reused.
        loginctl terminate-user "$user" 2>/dev/null || true
        userdel "$user"
        chown root:root "$home"
        chmod 700 "$home"
    fi
    if [[ -f $profile ]]; then
        if grep -q "^$user " /sys/kernel/security/apparmor/profiles 2>/dev/null; then apparmor_parser -R "$profile"; fi
        rm -f "$profile"
    fi
    for pkg in gh git; do
        if [[ -f $state/$pkg ]] && installed "$pkg"; then dpkg --remove "$pkg"; fi
    done
    rm -f "$state"/{uid,gh,git}
    rmdir "$state"
    exit 0
fi

echo "Install git, gh, wacli 0.31.0, Agent and mm for $user on Ubuntu $VERSION_ID $arch."
echo "Private home $home (0700), no sudo or Docker. Enable linger, AppArmor and the mm service."
echo "CPUQuota=${cpu:-400%}, MemoryMax=${memory:-8G}. Restart mm. No accounts will be connected."
[[ -d /run/systemd/system ]] || fail 'Boot this VM with systemd.'
packages=(ca-certificates curl openssl xz-utils git gh apparmor dbus-user-session)
if ! recent; then
    [[ $VERSION_ID == 24.04 ]] || fail 'Boot Linux 6.12 or newer for the box.'
    echo 'Also install the Ubuntu HWE kernel. Reboot before turning the hive on.'
    packages+=(linux-generic-hwe-24.04)
fi
if [[ -z $uid ]]; then
    [[ ! -e $home && ! -L $home && ! -e $profile ]] || fail 'Existing home or profile: preserve it elsewhere first.'
    install -d -m 700 "$state"
    useradd --create-home --user-group --home-dir "$home" --shell /bin/bash -K HOME_MODE=0700 "$user"
    uid=$(id -u "$user")
    echo "$uid" >"$state/uid"
fi
if ! managed || ! safe_groups; then fail 'Use only the dedicated user created by this installer, with no extra groups.'; fi
chmod 700 "$home"
for pkg in gh git; do installed "$pkg" || touch "$state/$pkg"; done
apt-get update
apt-get install -y --no-install-recommends --no-upgrade "${packages[@]}"
loginctl enable-linger "$user"
systemctl start "user@$uid.service"
armor >"$profile"
apparmor_parser -r "$profile"
# The official installer starts mm. Put its limits in place before the first start.
as_user mkdir -p "$units/$unit.d" "$bin"
settings | as_user tee "$drop" >/dev/null
as_user bash -eu -o pipefail -s -- "$arch" "$sha" <<'INSTALL'
umask 077
cd "$(mktemp -d)"
work=$PWD
trap 'rm -rf "$work"' EXIT
fetch() { curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 -o "$2" "$1"; }
fetch "https://github.com/steipete/wacli/releases/download/v0.31.0/wacli_0.31.0_linux_$1.tar.gz" wa.tar.gz
echo "$2  wa.tar.gz" | sha256sum -c -
tar -xzf wa.tar.gz ./wacli
install -m 755 wacli "$HOME/.local/bin/wacli"
if ! grep -qx '# Megamind hive' "$HOME/.profile"; then
    printf '\n# Megamind hive\nexport MEGAMIND_VAULT=file MEGAMIND_DESK=off PI_ACCOUNTS_MIRROR=0 AGENT_CACHE_KEEPER=0\n' >>"$HOME/.profile"
fi
echo 'Installing Agent…'
fetch https://github.com/GabrielMendonca1/agent/releases/latest/download/install.sh agent.sh
bash agent.sh --profile "$HOME/.agent" </dev/null >agent.log 2>&1 || { cat agent.log >&2; exit 1; }
echo 'Installing mm…'
fetch https://github.com/GabrielMendonca1/megamind/releases/latest/download/install.sh mm.sh
sh mm.sh </dev/null >mm.log 2>&1 || { cat mm.log >&2; exit 1; }
INSTALL
echo "Next: sudo -iu $user, then mm login --no-browser SERVER and mm hive connect."
recent || echo 'Reboot first to use the new kernel.'
