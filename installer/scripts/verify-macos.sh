#!/usr/bin/env bash
# Verifies a macOS release directory produced by installer/macos/build.sh.
# Read-only: mounts the DMG hidden and read-only, never opens the app UI,
# never publishes. Production checks are mandatory for channel=prod.
#
#   installer/scripts/verify-macos.sh DIR [--expect-team TEAMID] [--expect-site URL]
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
die() { printf 'verify-macos: FALHOU: %s\n' "$*" >&2; exit 1; }
dir=${1:?release dir}; shift
expect_team= expect_site=
while (($#)); do
  case $1 in
    --expect-team) expect_team=$2; shift 2 ;;
    --expect-site) expect_site=$2; shift 2 ;;
    *) die "unknown argument $1" ;;
  esac
done

(cd "$root" && go run ./pack check --dir "$dir") || die 'manifest/pacote'
field() { /usr/bin/plutil -extract "$1" raw -o - "$dir/manifest.json"; }
channel=$(field channel)
platform=$(field platform)
site=$(field site)
dmg="$dir/$(field package.file)"
[[ $platform == macos-arm64 ]] || die "plataforma $platform"
[[ -z $expect_site || $site == "$expect_site" ]] || die "site $site"

mnt=$(mktemp -d)
trap 'hdiutil detach -quiet "$mnt" 2>/dev/null || true; rmdir "$mnt" 2>/dev/null || true' EXIT
hdiutil attach -quiet -readonly -nobrowse -noautoopen -mountpoint "$mnt" "$dmg" || die 'DMG não monta'
app="$mnt/Instalar Megamind.app"
[[ -d $app ]] || die 'app ausente no DMG'
[[ $(ls -A "$mnt" | grep -v '^\.' ) == "Instalar Megamind.app" ]] || die 'conteúdo inesperado no DMG'

codesign --verify --strict --deep "$app" || die 'assinatura do app'
bundle=$(/usr/bin/plutil -extract CFBundleIdentifier raw -o - "$app/Contents/Info.plist")
lipo -archs "$app/Contents/MacOS/Instalar Megamind" | grep -qx arm64 || die 'binário não é arm64 puro'
cmp -s "$app/Contents/Resources/ux.json" "$root/shared/ux.json" || echo 'verify-macos: aviso: ux.json difere desta árvore'
for mode in completo terminal agente; do
  want=$(field "assistants.$mode.sha256")
  got=$(shasum -a 256 "$app/Contents/Resources/assistants/$mode.sh" | cut -d' ' -f1)
  [[ $got == "$want" ]] || die "assistente $mode difere do manifesto de release"
done
"$app/Contents/MacOS/Instalar Megamind" --verificar-pacote >/dev/null || die 'autoverificação do pacote'

info=$(codesign -dv --verbose=4 "$app" 2>&1)
if [[ $channel == prod ]]; then
  [[ $bundle == br.com.ogtecnologia.megamind.installer ]] || die "bundle id $bundle"
  team=$(field signing.team_id)
  [[ -z $expect_team || $team == "$expect_team" ]] || die "team $team"
  grep -qx "TeamIdentifier=$team" <<<"$info" || die 'TeamIdentifier difere do manifesto'
  grep -q '^Authority=Developer ID Application:' <<<"$info" || die 'não é Developer ID'
  grep -q 'flags=.*runtime' <<<"$info" || die 'hardened runtime ausente'
  grep -q '^Timestamp=' <<<"$info" || die 'sem carimbo de tempo seguro'
  spctl -a -t exec -vv "$app" || die 'Gatekeeper recusou o app'
  spctl -a -t open --context context:primary-signature -vv "$dmg" || die 'Gatekeeper recusou o DMG'
  xcrun stapler validate "$dmg" || die 'ticket de notarização não grampeado'
else
  [[ $bundle == br.com.ogtecnologia.megamind.installer.dev ]] || die "bundle id dev $bundle"
  grep -q '^Signature=adhoc' <<<"$info" || die 'dev deveria ser ad hoc'
  echo 'verify-macos: canal dev — assinatura ad hoc, NÃO distribuível (Gatekeeper recusa por desenho).'
fi
echo "verify-macos: ok $channel $(field package.file)"
