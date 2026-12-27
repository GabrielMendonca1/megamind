#!/bin/sh
{
main() {
set -eu
fail() { printf '%s\n' "mm: $*" >&2; exit 1; }
case $(uname -s) in Darwin) os=darwin;; Linux) os=linux;; *) fail 'Instalador disponível apenas para macOS e Linux.';; esac
for tool in curl openssl; do command -v "$tool" >/dev/null 2>&1 || fail "Falta o programa $tool."; done
case $(uname -m) in arm64|aarch64) arch=arm64;; x86_64) arch=amd64;; *) fail 'Arquitetura não suportada.';; esac
releases='https://github.com/GabrielMendonca1/megamind/releases' # MM_RELEASES
# A Megamind server writes its address here in the copy it offers, and points
# releases at itself when it has the files.
server='' # MM_SERVER
test_mode=0
if [ -n "${MM_BASE_URL:-}" ]; then
    printf '%s\n' "$MM_BASE_URL" | grep -Eq '^http://127\.0\.0\.1:[0-9]{1,5}$' || fail 'MM_BASE_URL serve só para testes: HTTP em 127.0.0.1.'
    test_mode=1 releases=$MM_BASE_URL/mm
fi
work=$(mktemp -d)
install_tmp= plist_tmp= unit_tmp=
trap 'rm -rf "$work"; [ -z "$install_tmp" ] || rm -f "$install_tmp"; [ -z "$plist_tmp" ] || rm -f "$plist_tmp"; [ -z "$unit_tmp" ] || rm -f "$unit_tmp"' EXIT
trap 'exit 1' HUP INT TERM
case "$releases" in
    # GitHub answers with redirects to its file host. A Megamind server does not.
    */releases) latest=$releases/latest/download/latest; files=$releases/download/v; redirects=3;;
    *) latest=$releases/latest; files=$releases/; redirects=0;;
esac
fetch() {
    set -- "$1" "$2" --proto '=https' --proto-redir '=https' --max-redirs "$redirects" --location
    [ "$test_mode" = 0 ] || set -- "$1" "$2" --proto '=http' --noproxy 127.0.0.1
    url=$1 out=$2; shift 2
    status=$(curl -q -fsS "$@" --tlsv1.2 --max-time 120 --max-filesize 268435456 -o "$out" -w '%{http_code}' "$url") || fail 'Falha no download.'
    [ "$status" = 200 ] || fail 'Resposta inesperada no download.'
}
if [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ]; then
    cp "$MM_TEST_PUBLIC_KEY" "$work/key.pem"
else
    cat >"$work/key.pem" <<'MM_PINNED_KEY'
-----BEGIN PUBLIC KEY-----
MIIBojANBgkqhkiG9w0BAQEFAAOCAY8AMIIBigKCAYEAoz6A/SYe2cax02AuBjUr
h6JtV7bQmTZBV9mpWUw7e53+De5cFnSitOln2NjCS7UT3g0lCYY/YoK69tQAuOB3
5HCEtu8AtlMb7oFlz2dnyIJCocSxKWbLHQ/+p0ekb0HktgmBaKOAhP+jAGozTcH0
yXI15r46YsNvynx+Lts6XxAPH5IGN0oxIGjAwefiazHCEYveNMycEtpfhruupAo+
auA0gaEJi6ULcmf3OJ7zBF81gwHQq5uYrw2epw3wot0BWAX6rd8qsKjmOupmtrBC
9YvhJ6lUHSNg6pffcc42W/O/658i1IENNT0T28ww5oFgT4Y+d5bSYByY0wxdyVXM
UNFUhzI1qla0eLtHOxFsdDZvA/TOWrZRBNu0cb8mXaFAcsZ307uc0qqt4RW/9bf/
kQ6pxEqkeBkWQle/rvm2uwqszb1LF+KcvqpohoTUw6prZN1XCSmSJoxZu1fPsG5O
3fXzwxQqzJMA0FglH+puPBx5cQ1wdBXlZJ5sp4OpeMTTAgMBAAE=
-----END PUBLIC KEY-----
MM_PINNED_KEY
fi
if [ -n "${MM_VERSION:-}" ]; then version=$MM_VERSION; else fetch "$latest" "$work/latest"; version=$(cat "$work/latest"); fi
printf '%s\n' "$version" | grep -Eq '^v?[0-9]{1,9}\.[0-9]{1,9}\.[0-9]{1,9}(-[A-Za-z0-9][A-Za-z0-9.-]{0,31})?$' || fail 'Versão inválida.'
case "$version" in *[!A-Za-z0-9.-]*) fail 'Versão inválida.';; esac
name=mm-$os-$arch
for file in SHA256SUMS SHA256SUMS.sig "$name"; do fetch "$files$version/$file" "$work/$file"; done
openssl dgst -sha256 -verify "$work/key.pem" -signature "$work/SHA256SUMS.sig" "$work/SHA256SUMS" >/dev/null || fail 'Assinatura inválida ou chave pública não provisionada.'
{
    IFS= read -r manifest_version && IFS= read -r channel
} < "$work/SHA256SUMS" || fail 'Manifesto incompleto.'
[ "$manifest_version" = "version $version" ] || fail 'Versão assinada não corresponde à versão solicitada.'
case "$channel" in
    'channel production') ;;
    'channel testing') [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ] || fail 'Release de teste não permitido.' ;;
    *) fail 'Canal inválido no manifesto.' ;;
esac
expected=$(awk -v name="$name" 'NR > 2 && $2 == name {
    count++; if (length($1) == 64 && $1 !~ /[^0-9a-f]/ && $0 == $1 "  " name) digest=$1
} END { if (count != 1 || digest == "") exit 1; print digest }' "$work/SHA256SUMS") || fail 'Checksum ausente ou inválido no manifesto.'
check_digest() {
    if [ "$os" = linux ]; then result=$(sha256sum "$1"); else result=$(shasum -a 256 "$1"); fi || fail 'Falha ao calcular checksum.'
    actual=${result%% *}
    [ -n "$actual" ] && [ "$actual" = "$expected" ] || fail 'Checksum inválido.'
}
check_digest "$work/$name"
mkdir -p "$HOME/.local/bin"
mm="$HOME/.local/bin/mm"
if ! cmp -s "$work/$name" "$mm"; then
    install_tmp=$(mktemp "$HOME/.local/bin/.mm.XXXXXX")
    install -m 755 "$work/$name" "$install_tmp"
    if [ -f "$mm" ]; then cp -p "$mm" "$install_tmp.previous"; mv -f "$install_tmp.previous" "$mm.previous"; fi
    check_digest "$install_tmp"
    mv -f "$install_tmp" "$mm"
fi
profile="$HOME/.zprofile"
[ "$os" = darwin ] || profile="$HOME/.profile"
if ! grep -Eq '^# Megamind mm PATH$|\.local/bin.*PATH|PATH.*\.local/bin' "$profile" 2>/dev/null; then
    printf '\n# Megamind mm PATH\nexport PATH="$HOME/.local/bin:$PATH"\n' >> "$profile"
fi
directory=$server
if [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ]; then
    directory=${MEGAMIND_DIRECTORY_URL:-$server}
fi
wait_daemon() {
    tries=0
    until "$mm" status --json 2>/dev/null | grep -q '"hub_proxy_v1"'; do
        tries=$((tries+1)); [ "$tries" -lt 20 ] || fail 'Daemon indisponível; confira o log.'; sleep 1
    done
}
if [ "${MM_NO_AUTOSTART:-}" != 1 ] && [ "$os" = linux ]; then
    # A service of this user, not of the system: mm works with the person's files.
    unit=megamind-mm.service
    units="$HOME/.config/systemd/user"
    XDG_RUNTIME_DIR=${XDG_RUNTIME_DIR:-/run/user/$(id -u)}; export XDG_RUNTIME_DIR
    # systemd expands % and reads \ and " inside quotes.
    quoted() { printf '"%s"' "$(printf '%s' "$1" | sed 's/[\\"]/\\&/g; s/%/%%/g')"; }
    mkdir -p "$units"
    unit_tmp=$(mktemp "$units/.mm.XXXXXX")
    {
        printf '[Unit]\nDescription=Megamind mm\n\n[Service]\n'
        # In ExecStart a $ would also be expanded.
        printf 'ExecStart=%s daemon\n' "$(quoted "$mm" | sed 's/\$/$$/g')"
        printf 'Environment=%s\n' "$(quoted "PATH=$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")"
        [ -z "$directory" ] || printf 'Environment=%s\n' "$(quoted "MEGAMIND_DIRECTORY_URL=$directory")"
        if [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ]; then
            printf 'Environment=%s\n' "$(quoted "MEGAMIND_HOME=$MEGAMIND_HOME")" MEGAMIND_VAULT=file "$(quoted "MEGAMIND_TEST_CA=$MEGAMIND_TEST_CA")"
        fi
        # The Agents mm started outlive a restart of mm.
        printf 'KillMode=process\nRestart=always\nRestartSec=10\n\n[Install]\nWantedBy=default.target\n'
    } > "$unit_tmp"
    chmod 644 "$unit_tmp"
    mv -f "$unit_tmp" "$units/$unit"
    { systemctl --user daemon-reload && systemctl --user enable "$unit" && systemctl --user restart "$unit"; } >/dev/null 2>&1 ||
        fail "mm instalado, mas sem início automático: o systemd deste usuário não respondeu. Entre como o próprio usuário (não com su) e rode o instalador de novo, ou use MM_NO_AUTOSTART=1 e rode '$mm daemon'."
    # Without lingering, systemd ends mm when the person logs out.
    user=$(id -un)
    loginctl enable-linger "$user" >/dev/null 2>&1 ||
        printf '%s\n' 'Para o mm continuar depois que você sair e voltar quando o servidor ligar, rode:' "  sudo loginctl enable-linger $user" >&2
    wait_daemon
elif [ "${MM_NO_AUTOSTART:-}" != 1 ]; then
    label=br.com.ogtecnologia.megamind.mm
    logs="$HOME/Library/Logs/megamind"
    agents="$HOME/Library/LaunchAgents"
    mkdir -p "$logs" "$agents"
    plist="$agents/$label.plist"
    plist_tmp=$(mktemp "$agents/.mm.XXXXXX")
    xml() { printf '%s' "$1" | sed 's/\&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g'; }
    plist_env() {
        [ -z "$directory" ] || printf '<key>MEGAMIND_DIRECTORY_URL</key><string>%s</string>\n' "$(xml "$directory")"
        # launchd starts with a bare PATH; headless Agents need the user's tools.
        printf '<key>PATH</key><string>%s</string>\n' "$(xml "$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin")"
        if [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ]; then
            printf '<key>MEGAMIND_HOME</key><string>%s</string>\n' "$(xml "$MEGAMIND_HOME")"
            printf '<key>MEGAMIND_VAULT</key><string>file</string>\n'
            printf '<key>MEGAMIND_TEST_CA</key><string>%s</string>\n' "$(xml "$MEGAMIND_TEST_CA")"
        fi
    }
    cat >"$plist_tmp" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>$label</string>
<key>ProgramArguments</key><array><string>$(xml "$mm")</string><string>daemon</string></array>
<key>EnvironmentVariables</key><dict>
<key>HOME</key><string>$(xml "$HOME")</string>
$(plist_env)
</dict>
<key>RunAtLoad</key><true/>
<key>ProcessType</key><string>Background</string>
<key>StandardOutPath</key><string>$(xml "$logs/mm.log")</string>
<key>StandardErrorPath</key><string>$(xml "$logs/mm.log")</string>
<key>KeepAlive</key><true/><key>ThrottleInterval</key><integer>10</integer>
</dict></plist>
PLIST
    domain=gui/$(id -u)
    if ! cmp -s "$plist" "$plist_tmp"; then
        # Unload the old definition BEFORE promoting the new plist: if the
        # unload fails, the old plist stays and a retry sees the difference
        # again (never a kickstart of an old loaded job).
        if launchctl print "$domain/$label" >/dev/null 2>&1; then
            launchctl bootout "$domain/$label" || true
            # bootout is asynchronous: bootstrapping before it finishes fails
            # with 37 "Operation already in progress" (seen on a real upgrade).
            waited=0
            while launchctl print "$domain/$label" >/dev/null 2>&1 && [ "$waited" -lt 20 ]; do sleep 0.5; waited=$((waited+1)); done
            if launchctl print "$domain/$label" >/dev/null 2>&1; then
                rm -f "$plist_tmp"
                fail 'Não foi possível recarregar o LaunchAgent; rode o instalador de novo.'
            fi
        fi
        if [ -f "$plist" ]; then cp -p "$plist" "$plist.megamind-bak-$(date -u +%Y%m%dT%H%M%SZ)-$$"; fi
        mv -f "$plist_tmp" "$plist"
    else
        rm -f "$plist_tmp"
    fi
    if launchctl print "$domain/$label" >/dev/null 2>&1; then launchctl kickstart -k "$domain/$label"; else
        booted=0
        for _ in 1 2 3 4 5; do
            if launchctl bootstrap "$domain" "$plist" 2>/dev/null; then booted=1; break; fi
            sleep 1
        done
        if [ "$booted" != 1 ]; then
            if [ "$test_mode" = 1 ] && [ -n "${MM_TEST_PUBLIC_KEY:-}" ]; then exit 75; fi
            fail 'Não foi possível registrar o LaunchAgent.'
        fi
    fi
    wait_daemon
fi
printf '%s\n' 'Instalado. Abra um novo terminal e execute:' "  mm login ${server:-<endereço do servidor>}" '  mm setup' '  mm onboard'
}
main "$@"
}
