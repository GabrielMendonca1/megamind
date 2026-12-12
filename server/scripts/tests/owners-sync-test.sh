#!/usr/bin/env bash
# Stub harness for ../megamind-owners-sync.sh. Runs unprivileged on macOS or
# Linux: system tools are fake executables on OWNERS_SYNC_PATH and every path
# lives under a temporary OWNERS_SYNC_ROOT. Needs jq and ssh-keygen.
# Usage: bash server/scripts/tests/owners-sync-test.sh
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
script=$here/../megamind-owners-sync.sh
for tool in jq ssh-keygen; do command -v "$tool" >/dev/null || { echo "missing $tool" >&2; exit 1; }; done
keydir=$(mktemp -d)
trap 'rm -rf -- "$keydir" "${H:-}"' EXIT
for name in a1 a2 b1 c1 d1 e1 m1; do
    ssh-keygen -q -t ed25519 -N '' -C "$name" -f "$keydir/$name" >/dev/null
done
key() { cut -d' ' -f1-2 "$keydir/$1.pub"; }

stub() { printf '#!/usr/bin/env bash\n%s\n' "$2" > "$H/bin/$1"; chmod +x "$H/bin/$1"; }

# Fresh world: managed owners alice, bob and carol; recovery account root.
setup() {
    rm -rf -- "${H:-}"
    H=$(mktemp -d)
    export H
    R=$H/root
    mkdir -p "$H/bin" "$H/fix/gh" "$R/etc/megamind" "$R/run/lock" "$R/etc/ssh/sshd_config.d" \
        "$R/etc/sudoers.d" "$R/home" "$R/var/lib/megamind-owners-sync"
    : > "$R/run/lock/megamind-owners-sync.lock"
    cat > "$R/etc/megamind/owners-sync.env" <<EOF
ORG=omni-ogtech
EXTRA_ALLOW=root
GH_TOKEN=gh-secret
MEGAMIND_BASE=https://mm.example/api/omni
MEGAMIND_TOKEN=mm-secret
EOF
    printf 'root:x:0:0::/root:/bin/bash\n' > "$H/passwd"
    : > "$H/groups"
    printf 'alice\nbob\ncarol\n' > "$R/var/lib/megamind-owners-sync/owners"
    cp "$R/var/lib/megamind-owners-sync/owners" "$R/var/lib/megamind-owners-sync/current-owners"
    for user in alice bob carol; do add_user "$user" "$R/home/$user"; done
    printf '%s github\n%s megamind:laptop\n' "$(key a1)" "$(key m1)" > "$R/home/alice/.ssh/authorized_keys"
    printf '%s\n' "$(key b1)" > "$R/home/bob/.ssh/authorized_keys"
    printf '%s\n' "$(key c1)" > "$R/home/carol/.ssh/authorized_keys"
    admins alice bob carol
    printf '%s\n' "$(key a1)" > "$H/fix/gh/alice.keys"
    printf '%s\n' "$(key b1)" > "$H/fix/gh/bob.keys"
    printf '%s\n' "$(key c1)" > "$H/fix/gh/carol.keys"
    megamind alice "$(key m1)"
    stub id 'case $1 in
-u) echo 0 ;;
-gn) echo "$2" ;;
-nG) awk -v u="$2" '\''$1 == u { printf "%s ", $2 } END { print "" }'\'' "$H/groups" ;;
*) exit 1 ;;
esac'
    stub getent 'case $1 in
passwd) grep "^$2:" "$H/passwd" ;;
group) exit 0 ;;
*) exit 2 ;;
esac'
    stub stat 'echo 0:600'
    stub flock 'exit 0'
    stub visudo 'exit 0'
    stub systemctl 'exit 0'
    stub sshd 'exit 0'
    stub adduser 'user=${!#}
printf "%s:x:1000:1000::%s:/bin/bash\n" "$user" "$H/root/home/$user" >> "$H/passwd"
mkdir -p "$H/root/home/$user"'
    stub usermod 'user=${!#}
for group in $(tr , " " <<< "$3"); do printf "%s %s\n" "$user" "$group" >> "$H/groups"; done'
    stub gpasswd 'grep -vxF "$2 $3" "$H/groups" > "$H/groups.new" || true; mv "$H/groups.new" "$H/groups"'
    stub runuser 'shift 3; exec "$@"'
    stub install 'args=()
while [[ $# -gt 0 ]]; do
    case $1 in -o|-g) shift 2 ;; *) args+=("$1"); shift ;; esac
done
exec /usr/bin/install "${args[@]}"'
    # Fixtures: admins.<page>.json, gh/<user>.keys, megamind.json; missing file = HTTP error.
    stub curl 'url=${!#}
for arg in "$@"; do [[ $arg != --config ]] || cat > /dev/null; done
case $url in
https://api.github.com/orgs/omni-ogtech/members\?role=admin*) file=$H/fix/admins.${url##*page=}.json ;;
https://github.com/*.keys) user=${url#https://github.com/}; file=$H/fix/gh/${user%.keys}.keys ;;
https://mm.example/api/omni/owners/ssh-keys) file=$H/fix/megamind.json ;;
*) exit 6 ;;
esac
[[ -f $file ]] || { echo "curl: (22) 503" >&2; exit 22; }
cat "$file"'
}

add_user() {
    printf '%s:x:1000:1000::%s:/bin/bash\n' "$1" "$2" >> "$H/passwd"
    mkdir -p "$2/.ssh"
    printf '%s sudo\n%s docker\n' "$1" "$1" >> "$H/groups"
    printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$1" > "$R/etc/sudoers.d/$1"
}
admins() {
    local login out='['
    for login in "$@"; do out+="{\"login\":\"$login\"},"; done
    printf '%s]\n' "${out%,}" > "$H/fix/admins.1.json"
}
# megamind <login> <key>...: one owner entry per call is enough for these cases.
megamind() {
    local login=$1 keys='' k
    shift
    for k in "$@"; do keys+="{\"public_key\":\"$k\",\"device_label\":\"laptop\"},"; done
    printf '{"org":"omni-ogtech","owners":[{"login":"%s","keys":[%s]}]}\n' "$login" "${keys%,}" > "$H/fix/megamind.json"
}
digest() {
    (cd "$R" && find . -path ./var/lib/megamind-owners-sync/backups -prune -o -print0 | LC_ALL=C sort -z |
        xargs -0 -I{} sh -c 'if [ -f "$1" ]; then printf "%s " "$1"; cksum < "$1"; else echo "$1"; fi' _ {})
    cat "$H/passwd" "$H/groups"
}
run() {
    set +e
    OWNERS_SYNC_ROOT=$R OWNERS_SYNC_PATH="$H/bin:$(dirname "$(command -v jq)"):$(dirname "$(command -v ssh-keygen)"):/usr/bin:/bin" \
        bash "$script" "$@" > "$H/out" 2>&1
    status=$?
    set -e
}
fail() { echo "FAIL: $current: $*" >&2; sed 's/^/    /' "$H/out" >&2; exit 1; }
expect_status() { [[ $status == "$1" ]] || fail "exit $status, want $1"; }
expect_log() { grep -qF -- "$1" "$H/out" || fail "log lacks: $1"; }
has_key() { grep -qF -- "$(key "$2")" "$R/home/$1/.ssh/authorized_keys" || fail "$1 lacks key $2"; }
in_allow() { grep -q "^AllowUsers.* $1\( \|$\)" "$R/etc/ssh/sshd_config.d/50-owners.conf" || fail "$1 not in AllowUsers"; }
not_in_allow() { ! grep -q "^AllowUsers.* $1\( \|$\)" "$R/etc/ssh/sshd_config.d/50-owners.conf" || fail "$1 in AllowUsers"; }
pass() { echo "ok - $current"; }

current='baseline sync succeeds'
setup
run
expect_status 0
grep -Eq 'SUCCESS org=omni-ogtech owners= *3 ' "$H/out" || fail 'no SUCCESS line'
has_key alice a1; has_key alice m1; has_key bob b1
in_allow alice; in_allow root
pass

current='GitHub [] aborts without changes'
setup
admins
before=$(digest)
run
expect_status 1
expect_log 'GitHub returned no owners'
[[ $(digest) == "$before" ]] || fail 'state changed'
pass

current='mass revocation aborts without changes'
setup
admins alice
before=$(digest)
run
expect_status 1
expect_log 'would revoke 2 of 3 current owners'
[[ $(digest) == "$before" ]] || fail 'state changed'
run --dry-run
expect_status 1
pass

current='mass revocation proceeds with --force'
run --force
expect_status 0
not_in_allow bob
[[ ! -e $R/etc/sudoers.d/bob && ! -e $R/home/bob/.ssh/authorized_keys ]] || fail 'bob not revoked'
pass

current='OWNERS_SYNC_MAX_REVOKE_RATIO raises the limit'
setup
admins alice
printf 'OWNERS_SYNC_MAX_REVOKE_RATIO=0.7\n' >> "$R/etc/megamind/owners-sync.env"
run
expect_status 0
not_in_allow carol
pass

current='ex-owner with an unexpected home does not block the others'
setup
mkdir -p "$H/elsewhere/.ssh" "$R/srv"
printf '%s\n' "$(key e1)" > "$H/elsewhere/.ssh/authorized_keys"
add_user erin "$R/srv/erin"
add_user frank "$R/home/frank"
rm -rf "$R/home/frank/.ssh"; ln -s "$H/elsewhere/.ssh" "$R/home/frank/.ssh"
printf 'alice\nbob\ncarol\nerin\nfrank\n' > "$R/var/lib/megamind-owners-sync/owners"
printf 'alice\nbob\ncarol\n' > "$R/var/lib/megamind-owners-sync/current-owners"
admins alice bob carol dave
printf '%s\n' "$(key d1)" > "$H/fix/gh/dave.keys"
for attempt in 1 2; do
    run
    expect_status 0
    expect_log 'former owner=erin has an unexpected home'
    expect_log 'former owner=frank has an unexpected home'
done
[[ ! -e $R/etc/sudoers.d/erin && ! -e $R/etc/sudoers.d/frank ]] || fail 'ex-owner sudoers kept'
! grep -q '^erin \|^frank ' "$H/groups" || fail 'ex-owner groups kept'
not_in_allow erin; not_in_allow frank
[[ -f $H/elsewhere/.ssh/authorized_keys ]] || fail 'root followed a symlinked .ssh'
has_key dave d1; in_allow dave; [[ -f $R/etc/sudoers.d/dave ]] || fail 'dave not granted'
grep -qxF dave "$R/var/lib/megamind-owners-sync/current-owners" || fail 'state not advanced'
pass

current='owner with an unexpected home is skipped, the others are synced'
setup
rm -rf "$R/home/carol/.ssh"; ln -s "$H" "$R/home/carol/.ssh"
admins alice bob carol dave
printf '%s\n' "$(key d1)" > "$H/fix/gh/dave.keys"
run
expect_status 1
expect_log 'owner=carol has an unexpected home'
expect_log '1 per-user failures'
has_key dave d1; in_allow dave; in_allow carol
[[ ! -e $H/authorized_keys ]] || fail 'root wrote through a symlinked .ssh'
grep -qxF dave "$R/var/lib/megamind-owners-sync/current-owners" || fail 'state not advanced'
pass

current='Megamind 503 keeps the current owner keys'
setup
rm "$H/fix/megamind.json"
admins alice bob carol dave
printf '%s\n' "$(key d1)" > "$H/fix/gh/dave.keys"
: > "$H/fix/gh/bob.keys"
before=$(cksum < "$R/home/alice/.ssh/authorized_keys")$(cksum < "$R/home/bob/.ssh/authorized_keys")
run
expect_status 0
expect_log 'Megamind source failed; keeping current owner keys'
[[ $(cksum < "$R/home/alice/.ssh/authorized_keys")$(cksum < "$R/home/bob/.ssh/authorized_keys") == "$before" ]] || fail 'current keys rewritten'
has_key alice m1; has_key bob b1; has_key dave d1
in_allow alice; in_allow dave
pass

current='a current owner left with zero keys aborts without changes'
setup
megamind bob
: > "$H/fix/gh/bob.keys"
before=$(digest)
run
expect_status 1
expect_log 'would leave owners with no keys: bob'
[[ $(digest) == "$before" ]] || fail 'state changed'
run --force
expect_status 0
[[ ! -s $R/home/bob/.ssh/authorized_keys ]] || fail 'bob keys not replaced with --force'
pass

current='sshd -t failure restores the previous SSH fragment byte for byte'
setup
frag=$R/etc/ssh/sshd_config.d/50-owners.conf
printf '# Managed by megamind-owners-sync\nAllowUsers alice bob carol root\nPermitRootLogin prohibit-password\n' > "$frag"
cp "$frag" "$H/fragment.before"
admins alice bob carol dave
printf '%s\n' "$(key d1)" > "$H/fix/gh/dave.keys"
# The new fragment (it allows dave) is rejected; the previous one validates.
stub sshd 'echo "sshd $*" >> "$H/calls"; ! grep -q " dave" "$H/root/etc/ssh/sshd_config.d/50-owners.conf"'
stub systemctl 'echo "systemctl $*" >> "$H/calls"'
run
expect_status 78
expect_log 'previous SSH fragment restored, no reload'
cmp -s "$frag" "$H/fragment.before" || fail 'previous fragment not restored byte for byte'
[[ $(grep -c '^sshd -t$' "$H/calls") == 2 ]] || fail 'restored fragment not revalidated'
! grep -q '^systemctl' "$H/calls" || fail 'ssh reloaded'
pass

current='sshd -t failure without a previous fragment leaves none'
setup
stub sshd 'exit 1'
run
expect_status 78
[[ ! -e $R/etc/ssh/sshd_config.d/50-owners.conf ]] || fail 'rejected fragment left in place'
pass

echo 'all owners-sync tests passed'

