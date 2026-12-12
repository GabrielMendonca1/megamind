#!/usr/bin/env bash
# Root-only owner reconciliation. No token or public-key contents in logs.
set -euo pipefail
umask 077
# OWNERS_SYNC_PATH and OWNERS_SYNC_ROOT exist for the stub harness in tests/;
# production leaves both unset.
export PATH=${OWNERS_SYNC_PATH:-/usr/sbin:/usr/bin:/sbin:/bin}
readonly root=${OWNERS_SYNC_ROOT-}
readonly config=$root/etc/megamind/owners-sync.env
readonly lock=$root/run/lock/megamind-owners-sync.lock
readonly state=$root/var/lib/megamind-owners-sync
readonly fragment=$root/etc/ssh/sshd_config.d/50-owners.conf
readonly sudoers_dir=$root/etc/sudoers.d
readonly home_base=$root/home
log() { printf '%s %s\n' "$(date -u +%FT%TZ)" "$*"; }
dry_run=no
force=no
for arg in "$@"; do
    case $arg in
        --dry-run) dry_run=yes ;;
        # Skips the mass-revocation and zero-key guards; an empty GitHub list always aborts.
        --force) force=yes ;;
        *) printf 'Usage: %s [--dry-run] [--force]\n' "$0" >&2; exit 2 ;;
    esac
done
[[ $(id -u) == 0 ]] || { log 'ERROR: run as root'; exit 1; }
[[ -f $config && ! -L $config && $(stat -c '%u:%a' "$config") == 0:600 ]] || exit 1
# shellcheck source=/dev/null
source "$config"
valid_login() { [[ $1 =~ ^[a-z0-9]([a-z0-9-]{0,37}[a-z0-9])?$ ]]; }
read -r -a allowed_orgs <<< "${OWNERS_SYNC_ALLOWED_ORGS-arca-tech-ltda omni-ogtech}"
valid_login "${ORG:-}" || exit 1
org_allowed=no
for allowed_org in "${allowed_orgs[@]}"; do
    if [[ $ORG == "$allowed_org" ]]; then org_allowed=yes; fi
done
[[ $org_allowed == yes ]] || { log 'ERROR: ORG is not allowlisted'; exit 1; }
: "${EXTRA_ALLOW:?missing recovery accounts}"
# Largest share of the current managed owners one run may revoke (0..1).
max_revoke_ratio=${OWNERS_SYNC_MAX_REVOKE_RATIO:-0.5}
if ! [[ $max_revoke_ratio =~ ^[01]?(\.[0-9]+)?$ && -n $max_revoke_ratio ]] ||
    ! awk -v r="$max_revoke_ratio" 'BEGIN { exit !(r + 0 <= 1) }'; then
    log 'ERROR: OWNERS_SYNC_MAX_REVOKE_RATIO must be between 0 and 1'; exit 1
fi
if [[ $dry_run == no ]]; then
    exec 9>"$lock"
    flock -w 30 9 || exit 1
fi
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
trap 'log "ERROR: sync failed at line $LINENO; review partial changes before retry"' ERR
read -r -a recovery <<< "$EXTRA_ALLOW"
[[ ${#recovery[@]} -gt 0 ]]
for user in "${recovery[@]}"; do valid_login "$user"; getent passwd "$user" >/dev/null; done
is_recovery() {
    local account
    for account in "${recovery[@]}"; do
        if [[ $1 == "$account" ]]; then return 0; fi
    done
    return 1
}

# Stage and validate each complete source independently before touching accounts.
# Credentials go over stdin, never argv. GitHub is required; Megamind is optional.
validate_keys() {
    local file=$1 user=$2 key
    while IFS= read -r key || [[ -n $key ]]; do
        [[ -n $key ]] || continue
        case "$key" in ssh-ed25519\ *|ssh-rsa\ *|ecdsa-sha2-nistp256\ *|ecdsa-sha2-nistp384\ *|ecdsa-sha2-nistp521\ *|sk-ssh-ed25519@openssh.com\ *|sk-ecdsa-sha2-nistp256@openssh.com\ *) ;; *) log "WARNING: invalid key type: $user"; return 1 ;; esac
        printf '%s\n' "$key" > "$work/key" || return 1
        ssh-keygen -lf "$work/key" >/dev/null 2>&1 || return 1
    done < "$file"
}
fetch_github() {
    local page=1 user count
    [[ -n ${GH_TOKEN:-} ]] || return 1
    : > "$work/github/owners"
    while :; do
        printf 'header = "Authorization: Bearer %s"\n' "$GH_TOKEN" |
            curl --config - --fail --silent --show-error --connect-timeout 15 --max-time 90 \
            --proto '=https' -H 'Accept: application/vnd.github+json' \
            "https://api.github.com/orgs/$ORG/members?role=admin&per_page=100&page=$page" > "$work/page.json" || return 1
        jq -e 'type == "array" and all(.[]; (.login | type == "string" and (test("[\\r\\n]") | not)))' "$work/page.json" >/dev/null || return 1
        jq -r '.[].login | ascii_downcase' "$work/page.json" >> "$work/github/owners" || return 1
        count=$(jq -er length "$work/page.json") || return 1
        [[ $count -eq 100 ]] || break
        page=$((page + 1))
    done
    LC_ALL=C sort -u "$work/github/owners" -o "$work/github/owners" || return 1
    while IFS= read -r user; do
        valid_login "$user" || return 1
        curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
            --connect-timeout 15 --max-time 90 "https://github.com/$user.keys" > "$work/github/$user.keys" || return 1
        validate_keys "$work/github/$user.keys" "$user" || return 1
    done < "$work/github/owners"
}
fetch_megamind_snapshot() {
    [[ ${MEGAMIND_BASE:-} == https://* && -n ${MEGAMIND_TOKEN:-} ]] || return 1
    printf 'header = "Authorization: Bearer %s"\n' "$MEGAMIND_TOKEN" |
        curl --config - --fail --silent --show-error --connect-timeout 15 --max-time 90 \
        --proto '=https' "${MEGAMIND_BASE%/}/owners/ssh-keys" > "$work/megamind.json" || return 1
    jq -e --arg org "$ORG" '
        .org == $org and (.owners | type == "array" and all(.[];
            (.login | type == "string" and (test("[\\r\\n]") | not)) and
            (.keys | type == "array" and all(.[];
                (.public_key | type == "string" and (test("[\\r\\n]") | not)) and
                (.device_label | type == "string")))))
    ' "$work/megamind.json" >/dev/null || return 1
}
stage_megamind_keys() {
    local user
    while IFS= read -r user; do
        valid_login "$user" || return 1
        jq -r --arg user "$user" '
            .owners[] | select((.login | ascii_downcase) == $user) | .keys[] |
            (.public_key | split(" ") | map(select(length > 0)) | .[0:2] | join(" ")) +
            " megamind:" + (.device_label | gsub("[\\r\\n\\t]"; " "))
        ' "$work/megamind.json" > "$work/megamind/$user.keys" || return 1
        validate_keys "$work/megamind/$user.keys" "$user" || return 1
    done < "$work/github/owners"
}
mkdir "$work/github" "$work/megamind"
directory_mode=no
snapshot=no
if fetch_megamind_snapshot; then
    snapshot=yes
    if jq -e '.directory_enforced == true' "$work/megamind.json" >/dev/null; then directory_mode=yes; fi
fi
if [[ ${OWNERS_SYNC_DIRECTORY:-0} == 1 && $directory_mode != yes ]]; then
    log 'ERROR: enforced directory source unavailable; no access changes'; exit 1
fi
if [[ $directory_mode == yes ]]; then
    # During direct-SSH retirement only reconcile already-managed accounts.
    # Do not provision new users or consult GitHub, even if the list is empty.
    jq -r '.owners[].login | ascii_downcase' "$work/megamind.json" | LC_ALL=C sort -u > "$work/directory-owners"
    : > "$work/github/owners"
    while IFS= read -r user; do
        valid_login "$user" || exit 1
        if grep -qxF "$user" "$state/owners" 2>/dev/null && getent passwd "$user" >/dev/null; then
            printf '%s\n' "$user" >> "$work/github/owners"
            : > "$work/github/$user.keys"
        fi
    done < "$work/directory-owners"
    stage_megamind_keys || { log 'ERROR: invalid directory keys; no access changes'; exit 1; }
    megamind_ok=yes
else
    if ! fetch_github; then
        log 'ERROR: GitHub source failed; no access changes'; exit 1
    fi
    # A 200 with [] (or a token that sees no admins) must never revoke everyone.
    [[ -s $work/github/owners ]] || { log 'ERROR: GitHub returned no owners; no access changes'; exit 1; }
    if [[ $snapshot == yes ]] && stage_megamind_keys; then megamind_ok=yes; else megamind_ok=no; log 'WARNING: Megamind source failed; keeping current owner keys'; fi
fi
unset GH_TOKEN MEGAMIND_TOKEN
log "sources directory=$directory_mode megamind=$megamind_ok"
getent group sudo >/dev/null
getent group docker >/dev/null
: > "$work/owners"
while IFS= read -r user; do
    if is_recovery "$user"; then continue; fi
    if getent passwd "$user" >/dev/null && ! grep -qxF "$user" "$state/owners" 2>/dev/null; then
        log "ERROR: unmanaged account collision: $user"; exit 1
    fi
    printf '%s\n' "$user" >> "$work/owners"
    # Prefer the device comment when the same key is in both sources.
    {
        if [[ $megamind_ok == yes ]]; then cat "$work/megamind/$user.keys"; fi
        cat "$work/github/$user.keys"
    } | awk 'NF >= 2 && !seen[$1 " " $2]++' > "$work/$user.keys"
done < "$work/github/owners"
: > "$work/former"
if [[ -f $state/owners ]]; then
    while IFS= read -r user; do
        if ! valid_login "$user"; then log 'WARNING: skipping invalid login in state registry'; continue; fi
        if ! is_recovery "$user" && ! grep -qxF "$user" "$work/owners"; then
            printf '%s\n' "$user" >> "$work/former"
        fi
    done < "$state/owners"
fi
# Guard against partial GitHub answers (e.g. a token without read:org sees only
# public members): refuse to revoke too many of the currently active owners.
current_file=$state/current-owners
[[ -f $current_file ]] || current_file=$state/owners
: > "$work/current"
if [[ -f $current_file ]]; then
    while IFS= read -r user; do
        if ! valid_login "$user"; then continue; fi
        if ! is_recovery "$user" && grep -qxF "$user" "$state/owners"; then
            printf '%s\n' "$user" >> "$work/current"
        fi
    done < "$current_file"
fi
current_count=$(($(wc -l < "$work/current")))
revoke_count=0
while IFS= read -r user; do
    if grep -qxF "$user" "$work/current"; then revoke_count=$((revoke_count + 1)); fi
done < "$work/former"
if [[ $current_count -gt 0 ]] &&
    awk -v r="$revoke_count" -v c="$current_count" -v m="$max_revoke_ratio" 'BEGIN { exit !(r > c * m) }'; then
    if [[ $force == no ]]; then
        log "ERROR: would revoke $revoke_count of $current_count current owners (max ratio $max_revoke_ratio); no access changes; rerun with --force if intended"
        exit 1
    fi
    log "WARNING: --force: revoking $revoke_count of $current_count current owners"
fi
# Validate every existing target before the first change. A bad target is
# handled per user, so one odd account never blocks the others or future runs.
safe_home() {
    local entry home
    entry=$(getent passwd "$1") || return 1
    home=$(cut -d: -f6 <<< "$entry")
    [[ $home == "$home_base/$1" && ! -L $home && ! -L $home/.ssh && ! -L $home/.ssh/authorized_keys ]] || return 1
    printf '%s\n' "$home"
}
: > "$work/skip-grant"
while IFS= read -r user; do
    if getent passwd "$user" >/dev/null && ! safe_home "$user" >/dev/null; then
        log "ERROR: owner=$user has an unexpected home; account left unchanged"
        printf '%s\n' "$user" >> "$work/skip-grant"
    fi
done < "$work/owners"
: > "$work/skip-keys"
while IFS= read -r user; do
    if getent passwd "$user" >/dev/null && ! safe_home "$user" >/dev/null; then
        log "WARNING: former owner=$user has an unexpected home; keys left in place, SSH blocked by AllowUsers"
        printf '%s\n' "$user" >> "$work/skip-keys"
    fi
done < "$work/former"
# Without Megamind the key set is incomplete: current owners keep their
# installed keys. No continuing owner may drop to zero keys without --force.
key_count() { if [[ -f $1 ]]; then grep -c '^[^#[:space:]]' "$1" || true; else echo 0; fi; }
planned_keys() { if grep -qxF "$1" "$work/keep-keys"; then echo kept; else key_count "$work/$1.keys"; fi; }
: > "$work/keep-keys"
: > "$work/no-keys"
while IFS= read -r user; do
    grep -qxF "$user" "$work/current" || continue
    ! grep -qxF "$user" "$work/skip-grant" || continue
    home=$(safe_home "$user") || continue
    installed=$(key_count "$home/.ssh/authorized_keys")
    if [[ $megamind_ok == no && -f $home/.ssh/authorized_keys ]]; then
        printf '%s\n' "$user" >> "$work/keep-keys"
        result=$installed
    else
        result=$(key_count "$work/$user.keys")
    fi
    if [[ $installed -gt 0 && $result -eq 0 ]]; then printf '%s\n' "$user" >> "$work/no-keys"; fi
done < "$work/owners"
if [[ -s $work/no-keys ]]; then
    if [[ $force == no ]]; then
        log "ERROR: would leave owners with no keys: $(tr '\n' ' ' < "$work/no-keys"); no access changes; rerun with --force if intended"
        exit 1
    fi
    log "WARNING: --force: leaving owners with no keys: $(tr '\n' ' ' < "$work/no-keys")"
fi
if [[ $dry_run == yes ]]; then
    while IFS= read -r user; do log "DRY RUN: sync $user (keys=$(planned_keys "$user"))"; done < "$work/owners"
    while IFS= read -r user; do log "DRY RUN: revoke $user"; done < "$work/former"
    exit 0
fi
# All usable sources are staged and validated; mutations start here.
install -d -m 700 "$state" "$state/backups"
backup="$state/backups/$(date -u +%Y%m%dT%H%M%S)-$$"
install -d -m 700 "$backup"
[[ ! -f $state/owners ]] || cp -a "$state/owners" "$backup/owners"
failures=0
# Called from `if`, so errexit is off inside: every step checks its own status.
revoke_user() {
    local user=$1 sudoers=$sudoers_dir/$1 groups group home
    if [[ -f $sudoers ]]; then cp -a "$sudoers" "$backup/$user.sudoers" || return 1; fi
    rm -f -- "$sudoers" || return 1
    getent passwd "$user" >/dev/null || return 0
    groups=$(id -nG "$user") || return 1
    for group in sudo docker; do
        if [[ " $groups " == *" $group "* ]]; then gpasswd -d "$user" "$group" >/dev/null || return 1; fi
    done
    if grep -qxF "$user" "$work/skip-keys"; then return 0; fi
    home=$(safe_home "$user") || return 1
    # Do not walk through a user-writable directory as root when removing keys.
    runuser -u "$user" -- rm -f -- "$home/.ssh/authorized_keys" || return 1
}
grant_user() {
    local user=$1 home group
    if ! getent passwd "$user" >/dev/null; then
        adduser --disabled-password --gecos '' "$user" >/dev/null || return 1
        # Reserve each account in state immediately, allowing retry after partial failure.
        printf '%s\n' "$user" >> "$state/owners" || return 1
    fi
    home=$(safe_home "$user") || return 1
    group=$(id -gn "$user") || return 1
    usermod -aG sudo,docker "$user" || return 1
    install -d -m 700 -o "$user" -g "$group" "$home/.ssh" || return 1
    if [[ -f $home/.ssh/authorized_keys ]]; then
        cp -a "$home/.ssh/authorized_keys" "$backup/$user.authorized_keys" || return 1
    fi
    if ! grep -qxF "$user" "$work/keep-keys"; then
        # An empty source set must also replace previously installed keys.
        install -m 600 -o "$user" -g "$group" "$work/$user.keys" "$home/.ssh/.authorized_keys.owners-new" || return 1
        mv -f "$home/.ssh/.authorized_keys.owners-new" "$home/.ssh/authorized_keys" || return 1
    fi
    printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$user" > "$work/sudoers" || return 1
    visudo -cf "$work/sudoers" >/dev/null || return 1
    if [[ -f $sudoers_dir/$user ]]; then cp -a "$sudoers_dir/$user" "$backup/$user.sudoers" || return 1; fi
    install -m 440 "$work/sudoers" "$sudoers_dir/$user" || return 1
}
# Revoke former owners before granting access. Keep accounts and homes for recovery.
while IFS= read -r user; do
    if revoke_user "$user"; then
        log "revoked owner=$user"
    else
        log "ERROR: revoking owner=$user failed; continuing"; failures=$((failures + 1))
    fi
done < "$work/former"
touch "$state/owners"
while IFS= read -r user; do
    if grep -qxF "$user" "$work/skip-grant"; then failures=$((failures + 1)); continue; fi
    if grant_user "$user"; then
        log "owner=$user keys=$(planned_keys "$user")"
    else
        log "ERROR: syncing owner=$user failed; continuing"; failures=$((failures + 1))
    fi
done < "$work/owners"
LC_ALL=C sort -u "$state/owners" -o "$state/owners"
{
    printf '# Managed by megamind-owners-sync; edit owners-sync.env, not this file.\nAllowUsers'
    { printf '%s\n' "${recovery[@]}"; cat "$work/owners"; } | LC_ALL=C sort -u | while read -r user; do printf ' %s' "$user"; done
    printf '\nPubkeyAuthentication yes\nPasswordAuthentication no\nKbdInteractiveAuthentication no\nMaxAuthTries 4\n'
    if is_recovery root; then printf 'PermitRootLogin prohibit-password\n'; else printf 'PermitRootLogin no\n'; fi
} > "$work/50-owners.conf"
had_fragment=no
if [[ -f $fragment ]]; then cp -a "$fragment" "$backup/50-owners.conf"; had_fragment=yes; fi
install -m 644 "$work/50-owners.conf" "$fragment"
# Put back the previous managed fragment (AllowUsers/PermitRootLogin); remove
# it only when there was none, so a failed sync never widens SSH access.
restore_fragment() {
    if [[ $had_fragment == yes ]]; then cp -a "$backup/50-owners.conf" "$fragment"; else rm -f "$fragment"; fi
}
if ! sshd -t; then
    if ! restore_fragment; then
        log "ERROR: sshd -t failed and the previous SSH fragment could not be restored; no reload; backup=$backup"
    elif ! sshd -t; then
        log "ERROR: sshd -t failed, and still fails with the previous SSH fragment; no reload; backup=$backup"
    else
        log "ERROR: sshd -t failed; previous SSH fragment restored, no reload; backup=$backup"
    fi
    exit 78
fi
if ! systemctl reload ssh; then
    restore_fragment
    sshd -t && systemctl reload ssh
    log "ERROR: SSH reload failed; previous fragment restored; backup=$backup"
    exit 78
fi
# Keep a permanent managed-account registry so a returning owner can rejoin.
install -m 600 "$work/owners" "$state/current-owners.new"
mv -f "$state/current-owners.new" "$state/current-owners"
if [[ $failures -gt 0 ]]; then
    log "ERROR: $failures per-user failures; other owners were synced; backup=$backup"
    exit 1
fi
log "SUCCESS org=$ORG owners=$(wc -l < "$work/owners") backup=$backup"
