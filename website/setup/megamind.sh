#!/usr/bin/env bash
# Megamind para macOS Apple Silicon: assistente técnico (o instalador nativo é
# o caminho comum). Rode como seu usuário, sem sudo. Contrato de saída
# megamind.setup/1 em docs/setup-assistant.md. Variáveis opcionais:
#   MEGAMIND_SETUP_RESULT=<arquivo>   JSON final gravado de forma atômica
#   MEGAMIND_SETUP_CONSENT=migrate-legacy,update-desktop
#   MEGAMIND_SETUP_CHECK=1            só inspeciona; nada é alterado
#   MEGAMIND_SETUP_UI=native          sem perguntas e sem mm login
#   MEGAMIND_SETUP_EXPECT_ACCOUNT=id  compara com a conta do mm; nunca troca
# A última linha do stdout é sempre "MEGAMIND_SETUP_RESULT <json>".
set -uo pipefail
umask 077
site='@SITE@'
mode='@MODE@'
mm_min='@MM_MIN@'
mm_sha='@MM_SHA@'
mm_releases='@MM_RELEASES@'
agent_tag='@AGENT_TAG@'
agent_sha='@AGENT_SHA@'
agent_repo='GabrielMendonca1/agent'
desktop_url='@DESKTOP_URL@'
desktop_sha='@DESKTOP_SHA@'
desktop_version='@DESKTOP_VERSION@'
app_id='br.com.ogtecnologia.megamind'
# Produtos anteriores, com outra identidade: não são versões ordenáveis do atual.
legacy_ids=' app.megamind.desktop com.gabrielmendonca.prometheus '
platform='macos-aarch64'
bin="$HOME/.local/bin"
mm="$bin/mm"
agent="$bin/agent"
home_app="$HOME/Applications/Megamind.app"
system_app='/Applications/Megamind.app'
result_file=${MEGAMIND_SETUP_RESULT:-${MEGAMIND_SETUP_STATUS_FILE:-}}
check=${MEGAMIND_SETUP_CHECK:-}
expect_account=${MEGAMIND_SETUP_EXPECT_ACCOUNT:-}
consent=",$(printf '%s' "${MEGAMIND_SETUP_CONSENT:-}" | tr -d ' ' | sed 's/replace_legacy_app/migrate-legacy/g; s/install_git/install-git/g'),"
interactive=0
if [[ ${MEGAMIND_SETUP_UI:-} != native ]] && { : </dev/tty; } 2>/dev/null && [[ -t 1 || -t 2 ]]; then interactive=1; fi

step=preflight finished=0 work='' swap_backup='' swap_target='' swap_new=''
mm_state=skipped mm_version='' agent_state=skipped agent_release='' desktop_state=skipped desktop_identity='' desktop_ver='' desktop_running=false desktop_shortcut=''
legacy_identity='' legacy_version='' legacy_state='' legacy_path='' backup_path='' need_consent=''
conn_state=not_checked site_match=null account_match=null conn_outcome=not_checked n_companies=0 n_enrolled=0 n_live=0 n_pending=0 n_link=0 n_errors=0
[[ $mode == agente ]] || mm_state=not_checked
agent_state=not_checked
[[ $mode != completo ]] || desktop_state=not_checked

say() { printf 'Megamind: %s\n' "$*"; }
js() {
  local s
  s=$(printf '%s' "$1" | LC_ALL=C tr -d '\000-\010\013\014\016-\037')
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  s=${s//$'\n'/\\n}
  s=${s//$'\r'/\\r}
  s=${s//$'\t'/\\t}
  printf '"%s"' "$s"
}
# Versões, identificadores e tags vindos de arquivos locais: só caracteres seguros.
clean() { local v=${1//[^A-Za-z0-9._+-]/}; printf '%s' "${v:0:64}"; }
opt() { if [[ -n $1 ]]; then js "$1"; else printf null; fi; }

render() {
  local list='' t
  for t in $need_consent; do list="$list${list:+,}$(js "$t")"; done
  [[ $next == consent ]] || list=''
  local legacy=null backup=null
  [[ -z $legacy_identity ]] || legacy="{\"identity\":$(js "$legacy_identity"),\"version\":$(opt "$legacy_version"),\"state\":$(js "${legacy_state:-kept}")}"
  [[ -z $backup_path ]] || backup="{\"path\":$(js "$backup_path")}"
  printf '{"schema":"megamind.setup/1","mode":%s,"platform":"%s","outcome":"%s","code":"%s","step":"%s","retryable":%s,"next":"%s","consent":[%s],"message":%s,' \
    "$(js "$mode")" "$platform" "$outcome" "$code" "$step" "$retryable" "$next" "$list" "$(js "$message")"
  printf '"components":{"mm":{"state":"%s","version":%s,"expected":"%s"},"agent":{"state":"%s","release":%s,"expected":"%s"},' \
    "$mm_state" "$(opt "$mm_version")" "$mm_min" "$agent_state" "$(opt "$agent_release")" "$agent_tag"
  printf '"desktop":{"state":"%s","identity":%s,"version":%s,"expected":%s,"running":%s,"shortcut":%s}},' \
    "$desktop_state" "$(opt "$desktop_identity")" "$(opt "$desktop_ver")" "$(opt "$desktop_version")" "$desktop_running" "$(opt "$desktop_shortcut")"
  printf '"legacy":%s,"backup":%s,"connection":{"state":"%s","site_match":%s,"account_match":%s,"outcome":"%s","companies":%d,"enrolled":%d,"live":%d,"pending":%d,"link_required":%d,"errors":%d}}' \
    "$legacy" "$backup" "$conn_state" "$site_match" "$account_match" "$conn_outcome" "$n_companies" "$n_enrolled" "$n_live" "$n_pending" "$n_link" "$n_errors"
}

# finish OUTCOME CODE NEXT RETRYABLE MESSAGE: grava o resultado e sai.
finish() {
  outcome=$1 code=$2 next=$3 retryable=$4 message=$5
  finished=1
  local rc=1
  case $outcome in
    ready|personal|installed) rc=0 ;;
    action_required) rc=3 ;;
    pending) rc=4 ;;
    unsupported) rc=2 ;;
  esac
  local json tmp
  json=$(render)
  if [[ -n $result_file ]]; then
    tmp="$result_file.$$.tmp"
    if printf '%s\n' "$json" >"$tmp" 2>/dev/null; then mv -f "$tmp" "$result_file" 2>/dev/null || rm -f "$tmp"; fi
  fi
  if [[ $rc == 0 ]]; then say "$message"; else say "$message" >&2; fi
  printf 'MEGAMIND_SETUP_RESULT %s\n' "$json"
  exit "$rc"
}

# Devolve o bundle anterior se a troca não terminou. Nunca apaga o anterior.
rollback() {
  [[ -n $swap_backup ]] || return 0
  if [[ -n $swap_new && -e $swap_target ]]; then mv "$swap_target" "$work/failed-$$.app" 2>/dev/null || return 1; fi
  if [[ ! -e $swap_target ]] && mv "$swap_backup" "$swap_target" 2>/dev/null; then
    [[ -z $legacy_identity || $legacy_path != "$swap_target" ]] || legacy_state=restored
    backup_path='' swap_backup=''
    return 0
  fi
  return 1
}
# shellcheck disable=SC2329 # Called by the EXIT trap below.
on_exit() {
  local rc=$?
  if [[ $finished == 0 ]]; then
    rollback
    finished=1
    trap - EXIT
    [[ -z $work ]] || rm -rf "$work"
    finish error internal retry true 'O assistente foi interrompido. Nada foi apagado; execute novamente.'
  fi
  [[ -z $work ]] || rm -rf "$work"
  return "$rc"
}
trap on_exit EXIT
trap 'exit 130' HUP INT TERM

# Executa com limite de tempo, sem ler o terminal.
limited() {
  local secs=$1 pid w rc
  shift
  "$@" </dev/null &
  pid=$!
  (
    i=0
    while ((i < secs)); do sleep 1; kill -0 "$pid" 2>/dev/null || exit 0; i=$((i + 1)); done
    kill -TERM "$pid"
  ) >/dev/null 2>&1 &
  w=$!
  wait "$pid"
  rc=$?
  kill "$w" >/dev/null 2>&1
  return "$rc"
}

# ver_ge A B: 0 se A >= B, 1 se menor, 2 se A não é uma versão.
ver_ge() {
  local re='^v?([0-9]{1,9})\.([0-9]{1,9})\.([0-9]{1,9})(-[0-9A-Za-z.-]+)?$' a1 a2 a3 ap b1 b2 b3 bp
  [[ $1 =~ $re ]] || return 2
  a1=$((10#${BASH_REMATCH[1]})) a2=$((10#${BASH_REMATCH[2]})) a3=$((10#${BASH_REMATCH[3]})) ap=${BASH_REMATCH[4]}
  [[ $2 =~ $re ]] || return 2
  b1=$((10#${BASH_REMATCH[1]})) b2=$((10#${BASH_REMATCH[2]})) b3=$((10#${BASH_REMATCH[3]})) bp=${BASH_REMATCH[4]}
  ((a1 != b1)) && { ((a1 > b1)) && return 0 || return 1; }
  ((a2 != b2)) && { ((a2 > b2)) && return 0 || return 1; }
  ((a3 != b3)) && { ((a3 > b3)) && return 0 || return 1; }
  [[ -z $ap ]] && return 0
  [[ -z $bp ]] && return 1
  [[ $ap != "$bp" ]] || return 0
  # Números do canal Desktop não são lexicográficos (.10 > .2).
  # Para canais diferentes ou desconhecidos não autorize a substituição.
  local suffix='^-megamind\.([0-9]{1,9})$' n
  [[ $ap =~ $suffix ]] || return 2
  n=$((10#${BASH_REMATCH[1]}))
  [[ $bp =~ $suffix ]] || return 2
  ((n >= 10#${BASH_REMATCH[1]}))
}

ask() { # ask PERGUNTA: só com terminal interativo; padrão é não.
  [[ $interactive == 1 ]] || return 1
  local answer
  printf '%s [s/N] ' "$1" >/dev/tty
  IFS= read -r answer </dev/tty || return 1
  [[ $answer == s || $answer == S || $answer == sim || $answer == Sim ]]
}

fetch() { # fetch PARTE URL SHA EXT
  local file="$work/$1.$4" digest
  say "Baixando $1…"
  if ! curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 300 "$2" -o "$file"; then
    finish error download_failed retry true "Falha ao baixar $1. Confira a conexão e execute novamente; nada foi alterado nesta etapa."
  fi
  digest=$(shasum -a 256 "$file") || finish error integrity retry true "Não foi possível conferir $1."
  [[ ${digest%% *} == "$3" ]] || finish error integrity retry true "Integridade de $1 não confirmada. Baixe o assistente novamente; nada foi alterado nesta etapa."
}

inspect_mm() {
  mm_version=''
  if [[ ! -e $mm && ! -L $mm ]]; then mm_state=missing; return; fi
  local out arch r
  if [[ ! -f $mm || ! -x $mm ]]; then mm_state=foreign; return; fi
  arch=$(file -b "$mm" 2>/dev/null)
  out=$(limited 20 "$mm" version 2>/dev/null) || { mm_state=foreign; return; }
  out=${out%%$'\n'*}
  mm_version=$(clean "$out")
  [[ $mm_version == "$out" ]] || { mm_state=foreign; return; }
  ver_ge "$mm_version" "$mm_min"
  r=$?
  case $r in
    0) mm_state=current ;;
    1) mm_state=outdated ;;
    *) mm_state=foreign; return ;;
  esac
  # O binário oficial certo para este Mac é arm64; o x86_64 é reinstalado.
  [[ $arch != *Mach-O* || $arch == *arm64* ]] || mm_state=outdated
}

is_agent_launcher() {
  [[ -f $1 ]] || return 1
  local size
  size=$(wc -c <"$1" 2>/dev/null | tr -d ' ')
  [[ -n $size && $size -lt 65536 ]] || return 1
  grep -q 'agent-update.mjs' "$1" 2>/dev/null && grep -q 'OVERLAY_REPO' "$1" 2>/dev/null
}

inspect_agent() {
  agent_release=''
  if [[ ! -e $agent && ! -L $agent ]]; then agent_state=missing; return; fi
  # Outro programa chamado agent (outro fornecedor) não é executado nem trocado.
  is_agent_launcher "$agent" || { agent_state=foreign; return; }
  local out line tag repo
  if ! out=$(limited 60 "$agent" overlay-status 2>/dev/null); then agent_state=foreign; return; fi
  line=$(grep -m 1 '^Release: ' <<<"$out" || true)
  if [[ $line =~ ^Release:\ ([^ ]+)\ \(assetId\ [^,]+,\ repo\ ([^\)]+)\) ]]; then
    tag=${BASH_REMATCH[1]} repo=${BASH_REMATCH[2]}
    agent_release=$(clean "$tag")
    if [[ $repo != "$agent_repo" ]]; then agent_state=foreign
    elif ver_ge "$tag" "$agent_tag"; then agent_state=current
    elif [[ $? == 1 ]]; then agent_state=outdated
    else agent_state=foreign; fi
  else
    # Release: unknown = checkout ou instalação local; preservada.
    agent_state=foreign
  fi
}

# bundle_info CAMINHO: bi_id, bi_ver e bi_ok (executável arm64 presente).
bundle_info() {
  local plist="$1/Contents/Info.plist" exe kind
  bi_id='' bi_ver='' bi_ok=0
  [[ -f $plist ]] || return 0
  bi_id=$(clean "$(plutil -extract CFBundleIdentifier raw -o - "$plist" 2>/dev/null)")
  bi_ver=$(plutil -extract CFBundleShortVersionString raw -o - "$plist" 2>/dev/null)
  [[ $bi_ver == "$(clean "$bi_ver")" ]] || bi_ver=''
  exe=$(plutil -extract CFBundleExecutable raw -o - "$plist" 2>/dev/null)
  if [[ -n $exe && $exe != */* && -f "$1/Contents/MacOS/$exe" && -x "$1/Contents/MacOS/$exe" ]]; then
    kind=$(file -b "$1/Contents/MacOS/$exe" 2>/dev/null)
    if [[ $kind == *Mach-O* && $kind == *arm64* ]]; then bi_ok=1; fi
  fi
}
is_legacy() { [[ -n $1 && $legacy_ids == *" $1 "* ]]; }
running() { # Caminho lógico e físico (ex.: /var e /private/var).
  local phys list
  phys=$(cd "$1" 2>/dev/null && pwd -P) || phys=$1
  list=$(ps -axww -o comm= 2>/dev/null)
  [[ $list == *"$1/Contents/"* || $list == *"$phys/Contents/"* ]]
}

inspect_desktop() {
  local path kind
  target=$home_app target_kind=none target_ok=0
  desktop_identity='' desktop_ver=''
  for path in "$home_app" "$system_app"; do
    [[ -e $path || -L $path ]] || continue
    bundle_info "$path"
    if [[ ! -d $path || -L $path ]]; then kind=foreign
    elif [[ $bi_id == "$app_id" ]]; then kind=ours
    elif is_legacy "$bi_id"; then kind=legacy
    else kind=foreign; fi
    if [[ $kind == legacy && -z $legacy_identity ]]; then
      legacy_identity=$bi_id legacy_version=$bi_ver legacy_state=kept legacy_path=$path
    fi
    if [[ $kind == ours && $target_kind != ours ]]; then
      target=$path target_kind=ours desktop_identity=$bi_id desktop_ver=$bi_ver target_ok=$bi_ok
    elif [[ $path == "$home_app" ]]; then
      target_kind=$kind
      [[ $kind != foreign ]] || { desktop_identity=$bi_id desktop_ver=$bi_ver; }
    fi
  done
  case $target_kind in
    ours)
      if [[ $desktop_ver == "$desktop_version" && $target_ok == 1 ]]; then desktop_state=current
      elif [[ $desktop_ver == "$desktop_version" ]]; then desktop_state=damaged
      elif ver_ge "$desktop_ver" "$desktop_version"; then
        if [[ $target_ok == 1 ]]; then desktop_state=current; else desktop_state=foreign; fi
      elif [[ $? == 1 ]]; then desktop_state=outdated
      else desktop_state=foreign; fi ;;
    foreign) desktop_state=foreign ;;
    *) desktop_state=missing ;;
  esac
  # Aberto no caminho de destino: nosso app ou o anterior que seria movido.
  desktop_running=false
  if [[ $target_kind == ours || $target_kind == legacy ]] && running "$target"; then desktop_running=true; fi
  local link="$bin/herdr-app"
  if [[ -L $link ]]; then
    [[ $(readlink "$link") == "$target/Contents/MacOS/Megamind" ]] && desktop_shortcut=ok || desktop_shortcut=other
  elif [[ -e $link ]]; then desktop_shortcut=foreign
  else desktop_shortcut=missing; fi
}

install_desktop() {
  step=desktop
  fetch desktop "$desktop_url" "$desktop_sha" tar.gz
  local stage="$work/stage" sig signed=false
  mkdir -p "$stage"
  tar -xzf "$work/desktop.tar.gz" -C "$stage" 2>/dev/null || finish error integrity retry true 'O pacote do Megamind está incompleto. Execute novamente.'
  [[ $(ls -A "$stage") == Megamind.app ]] || finish error verify_failed retry false 'O pacote não contém só o Megamind esperado. Nada foi alterado.'
  bundle_info "$stage/Megamind.app"
  [[ $bi_id == "$app_id" && $bi_ver == "$desktop_version" && $bi_ok == 1 ]] || finish error verify_failed retry false 'O pacote baixado não corresponde ao manifesto (identidade, versão ou executável). Nada foi alterado.'
  # Como o instalador oficial: app com Developer ID é verificado e não muda;
  # build ad hoc recebe o PATH de ~/.local/bin e é reassinado ad hoc.
  if sig=$(codesign -dvv "$stage/Megamind.app" 2>&1); then
    if grep -q '^Authority=Developer ID Application:' <<<"$sig"; then signed=true
    elif ! grep -qx 'Signature=adhoc' <<<"$sig"; then finish error verify_failed retry false 'Assinatura do Megamind não reconhecida. Nada foi alterado.'; fi
  elif ! grep -q 'code object is not signed at all' <<<"$sig"; then
    finish error verify_failed retry false 'Assinatura do Megamind não reconhecida. Nada foi alterado.'
  fi
  if [[ $signed == true ]]; then
    codesign --verify --deep --strict "$stage/Megamind.app" >/dev/null 2>&1 || finish error verify_failed retry false 'Assinatura do Megamind inválida. Nada foi alterado.'
  else
    if ! /usr/libexec/PlistBuddy -c "Add :LSEnvironment:PATH string $bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin" "$stage/Megamind.app/Contents/Info.plist" >/dev/null 2>&1 ||
       ! codesign --force --sign - "$stage/Megamind.app" >/dev/null 2>&1; then
      finish error install_failed retry true 'Não foi possível preparar o Megamind. Nada foi alterado.'
    fi
  fi
  local before="$target|$desktop_state|$desktop_ver|$legacy_version"
  # Revalida e troca: o anterior vai para backup (nunca é apagado) e volta se algo falhar.
  inspect_desktop
  [[ $before == "$target|$desktop_state|$desktop_ver|$legacy_version" ]] || finish error verify_failed retry true 'O aplicativo mudou durante a instalação. Verifique novamente.'
  [[ $desktop_running == false ]] || finish action_required app_running close_app false 'Feche o Megamind e execute novamente. Nada foi alterado.'
  mkdir -p "${target%/*}" 2>/dev/null
  swap_target=$target swap_new=''
  if [[ -e $target ]]; then
    local dir
    dir="$HOME/Library/Application Support/Megamind Setup/backup/$(date +%Y%m%d-%H%M%S)-$$"
    mkdir -p "$dir" || finish error install_failed retry true 'Não foi possível preparar o backup. Nada foi alterado.'
    mv "$target" "$dir/Megamind.app.previous" || finish error install_failed retry true 'Não foi possível mover a versão anterior para o backup. Nada foi alterado.'
    swap_backup="$dir/Megamind.app.previous" backup_path=$swap_backup
    [[ $legacy_path != "$target" ]] || legacy_state=moved
  fi
  swap_new=1
  if ! mv "$stage/Megamind.app" "$target"; then
    rollback
    finish error install_failed retry true 'Falha ao instalar o Megamind. A versão anterior foi mantida.'
  fi
  bundle_info "$target"
  if [[ $bi_id != "$app_id" || $bi_ver != "$desktop_version" || $bi_ok != 1 ]]; then
    rollback
    finish error verify_failed retry true 'A instalação não pôde ser confirmada. A versão anterior foi mantida.'
  fi
  swap_backup='' swap_new=''
  local was=$desktop_state
  desktop_identity=$app_id desktop_ver=$desktop_version desktop_running=false
  [[ $was == missing ]] && desktop_state=installed || desktop_state=updated
  # herdr-app no terminal: cria ou corrige só um link; arquivo comum é preservado.
  local link="$bin/herdr-app"
  if [[ -L $link || ! -e $link ]]; then
    mkdir -p "$bin" && ln -sfn "$target/Contents/MacOS/Megamind" "$link" && desktop_shortcut=ok
  fi
  # Registro no Launch Services só para o perfil real desta conta.
  local account_home
  account_home=$(dscl . -read "/Users/$(id -un)" NFSHomeDirectory 2>/dev/null | sed -n 's/^NFSHomeDirectory: //p')
  if [[ -n $account_home && $(cd "$account_home" 2>/dev/null && pwd -P) == "$(cd "$HOME" && pwd -P)" ]]; then
    /System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister -f "$target" >/dev/null 2>&1 || true
  fi
}

# Resume mm status --json e mm companies --json (JSON lido pelo JavaScript do sistema).
read_connection() {
  step=login
  local status companies summary
  status=$(limited 30 "$mm" status --json 2>/dev/null) || finish error mm_status_failed retry true 'Não foi possível ler o estado do mm. Abra o Megamind ou execute novamente.'
  summary=$(osascript -l JavaScript -e 'function run(a){try{var s=JSON.parse(a[0]).status;if(!s||typeof s.signed_in!=="boolean")return "invalid";var id=s.account&&s.account.id?String(s.account.id):"";return [s.signed_in?1:0,String(s.site||"").replace(/\s/g,""),id.replace(/\s/g,"")||"-"].join("\t")}catch(e){return "invalid"}}' "$status" 2>/dev/null)
  [[ $summary != invalid && -n $summary ]] || finish error mm_outdated retry false 'Esta versão do mm não informa o estado esperado. Atualize o mm.'
  local signed current account
  IFS=$'\t' read -r signed current account <<<"$summary"
  if [[ $signed != 1 ]]; then conn_state=signed_out conn_outcome=not_checked; return 1; fi
  conn_state=signed_in
  if [[ ${current%/} != "$site" ]]; then site_match=false conn_outcome=site_mismatch; return 0; fi
  site_match=true
  if [[ -n $expect_account ]]; then
    if [[ $account == "$expect_account" ]]; then account_match=true; else account_match=false conn_outcome=account_mismatch; return 0; fi
  fi
  step=companies
  companies=$(limited 30 "$mm" companies --json 2>/dev/null) || finish error companies_failed retry true 'Não foi possível ler as empresas no mm. Sua sessão foi preservada; execute novamente.'
  # Como mm doctor: conectado = computador registrado (enrolled) e stream "sse"
  # com o mm rodando; registrado sem stream ativo ainda não é conexão.
  summary=$(osascript -l JavaScript -e 'function run(a){try{var s=JSON.parse(a[0]),l=JSON.parse(a[1]);if(!Array.isArray(l))return "invalid";var up=s.daemon===true,st=(s.status&&s.status.streams)||{},n=0,e=0,v=0,p=0,k=0,x=0;l.forEach(function(c){if(!c||c.slug==="lumen"||c.scope||c.expires_at)return;n++;var d=String(c.directory_state||""),m=String(c.stream||st[c.slug]||"");if(c.enrolled===true)e++;if(d==="link_required")k++;else if(d==="failed"||d==="error")x++;else if(c.enrolled===true){if(up&&m==="sse")v++;else if(up&&m==="denied")x++}else if(d!=="pending"&&c.sync_error)x++;else p++});return [n,e,v,p,k,x].join(" ")}catch(err){return "invalid"}}' "$status" "$companies" 2>/dev/null)
  [[ $summary =~ ^[0-9]+\ [0-9]+\ [0-9]+\ [0-9]+\ [0-9]+\ [0-9]+$ ]] || finish error mm_outdated retry false 'Esta versão do mm não lista empresas no formato esperado. Atualize o mm.'
  read -r n_companies n_enrolled n_live n_pending n_link n_errors <<<"$summary"
  if ((n_companies == 0)); then conn_outcome=personal
  elif ((n_live == n_companies)); then conn_outcome=connected
  elif ((n_live > 0)); then conn_outcome=partial
  elif ((n_link > 0)); then conn_outcome=link_required
  elif ((n_errors > 0)); then conn_outcome=error
  elif ((n_enrolled > 0)); then conn_outcome=registered
  else conn_outcome=pending; fi
  return 0
}

conclude() {
  case $conn_outcome in
    connected) finish ready ready open_app false 'Megamind conectado. Abra o Megamind para trabalhar com sua equipe.' ;;
    partial) finish ready partial open_app false 'Megamind conectado a parte das empresas. As demais aparecem quando o acesso e a conexão forem confirmados.' ;;
    personal) finish personal no_org open_app false 'Conta pronta para uso pessoal. Nenhuma empresa ainda: aceite um convite para trabalhar em equipe.' ;;
    registered) finish pending registered wait_sync true 'Registro deste computador confirmado na empresa. A conexão ainda não está ativa; abra o Megamind e confira novamente em instantes.' ;;
    pending) finish pending sync_pending wait_sync true 'Conta conectada. Aguardando a confirmação da empresa; confira novamente em instantes.' ;;
    link_required) finish pending link_required contact_admin false 'Seu perfil anterior precisa ser vinculado pelo responsável da empresa. Sua sessão foi preservada.' ;;
    error) finish error company_sync_error retry true 'A sincronização com a empresa falhou. Sua sessão foi preservada; tente novamente.' ;;
    site_mismatch) finish action_required site_mismatch switch_account false 'O mm está conectado a outro site. A sessão atual foi preservada; troque de conta só se quiser.' ;;
    account_mismatch) finish action_required account_mismatch switch_account false 'O mm está conectado a outra conta. A sessão atual foi preservada; troque de conta só se quiser.' ;;
  esac
  finish error internal retry true 'Estado de conexão desconhecido.'
}

# --- Pré-requisitos (nada é alterado) ---
if [[ $(uname -s) != Darwin ]]; then finish unsupported unsupported_platform manual false 'Use este assistente no macOS Apple Silicon.'; fi
if [[ $(uname -m) != arm64 ]]; then
  if [[ $(sysctl -n sysctl.proc_translated 2>/dev/null) == 1 ]]; then finish unsupported unsupported_platform manual false 'Abra o Terminal nativo (sem Rosetta) e execute novamente.'; fi
  finish unsupported unsupported_platform manual false 'Este assistente é para Mac com Apple Silicon.'
fi
[[ $EUID != 0 ]] || finish unsupported elevated manual false 'Execute sem sudo, como seu usuário.'
case $mode in completo|terminal|agente) ;; *) finish error internal manual false 'Assistente inválido. Baixe novamente.' ;; esac
for tool in curl shasum tar plutil file codesign osascript; do
  command -v "$tool" >/dev/null 2>&1 || finish error missing_tools manual false "Ferramenta do sistema ausente: $tool."
done
work=$(mktemp -d) || finish error internal retry true 'Não foi possível criar a pasta temporária.'

# --- Inspeção ---
[[ $mode == agente ]] || inspect_mm
inspect_agent
[[ $mode != completo ]] || inspect_desktop

if [[ $mm_state == foreign ]]; then
  step=mm
  finish action_required foreign_mm manual false 'Há um mm não reconhecido em ~/.local/bin. Ele foi preservado; revise-o antes de continuar.'
fi
if [[ $agent_state == foreign ]]; then
  step=agent
  finish action_required foreign_agent manual false 'Há um Agent não reconhecido ou instalado localmente em ~/.local/bin. Ele foi preservado; revise-o antes de continuar.'
fi
if [[ $mode == completo ]]; then
  step=desktop
  [[ $desktop_state != foreign ]] || finish action_required foreign_app manual false 'Há outro aplicativo chamado Megamind em Aplicativos. Ele foi preservado; mova-o você mesmo para continuar.'
  if [[ $desktop_state != current && ! -w ${target%/*} && -e ${target%/*} ]]; then
    finish action_required permission_required manual false 'Sem permissão para atualizar o Megamind nesta pasta. Nada foi alterado.'
  fi
  [[ $desktop_state == current || $desktop_running == false ]] || finish action_required app_running close_app false 'Feche o Megamind para continuar. Nada foi alterado.'
  [[ $desktop_state == current || -z $legacy_identity ]] || need_consent='migrate-legacy'
  [[ $desktop_state != outdated ]] || need_consent="$need_consent update-desktop"
fi
missing=''
for token in $need_consent; do
  [[ $consent == *",$token,"* ]] && continue
  [[ -z $check ]] || { missing="$missing $token"; continue; }
  case $token in
    migrate-legacy) ask "Encontramos o Megamind anterior ($legacy_identity ${legacy_version:-?}). Instalar o Megamind atual e guardar o anterior em backup (nada é apagado)?" || missing="$missing $token" ;;
    update-desktop) ask "Atualizar o Megamind $desktop_ver para $desktop_version, guardando a versão atual em backup?" || missing="$missing $token" ;;
  esac
done
if [[ -n $missing ]]; then
  need_consent=$missing
  finish action_required consent_required consent false 'É preciso autorizar a troca do Megamind instalado. Nada foi alterado.'
fi
need_consent=''
if [[ -n $check ]]; then
  for s in "$mm_state" "$agent_state" "$desktop_state"; do
    case $s in missing|outdated|damaged) step=preflight; finish action_required install_required install false 'Há componentes para instalar ou atualizar. Nada foi alterado.' ;; esac
  done
fi

# --- Instalação: só o necessário ---
if [[ -z $check ]]; then
  if [[ $mm_state == missing || $mm_state == outdated ]]; then
    step=mm was=$mm_state
    # Resolva latest uma vez. O bootstrap exige manifesto assinado para
    # a versão escolhida; nem rollback do feed nem MM_VERSION herdada
    # podem rebaixar uma instalação (inclusive de outra arquitetura).
    if ! curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 120 --max-filesize 128 "$mm_releases/latest/download/latest" -o "$work/latest.txt"; then
      finish error download_failed retry true 'Não foi possível consultar a versão do mm.'
    fi
    candidate=$(<"$work/latest.txt")
    ver_ge "$candidate" "$mm_min" || finish error mm_outdated retry true "A versão publicada do mm não atende ao mínimo $mm_min."
    fetch mm "$site/baixar/mm/install.sh" "$mm_sha" sh
    inspect_mm
    if [[ $mm_state != "$was" ]] || { [[ $was == outdated ]] && ! ver_ge "$candidate" "$mm_version"; }; then
      finish error verify_failed retry true 'O mm mudou ou é mais recente que o pacote disponível. A instalação foi preservada.'
    fi
    MM_VERSION=$candidate limited 600 /bin/sh "$work/mm.sh" >&2 || finish error install_failed retry true 'Falha ao instalar o mm. A versão anterior, se havia, foi mantida.'
    inspect_mm
    [[ $mm_state == current ]] || { mm_state=failed; finish error mm_outdated retry true "O mm instalado não atende à versão mínima $mm_min."; }
    [[ $was == missing ]] && mm_state=installed || mm_state=updated
  fi
  if [[ $agent_state == missing || $agent_state == outdated ]]; then
    step=agent was=$agent_state
    fetch agent "https://github.com/$agent_repo/releases/download/$agent_tag/install.sh" "$agent_sha" sh
    inspect_agent
    [[ $agent_state == "$was" ]] || finish error verify_failed retry true 'O Agent mudou durante a instalação. Verifique novamente.'
    if [[ $interactive == 1 ]]; then AGENT_VERSION=$agent_tag /bin/bash "$work/agent.sh" >&2 </dev/tty
    else AGENT_VERSION=$agent_tag limited 1800 /bin/bash "$work/agent.sh" >&2; fi || finish error install_failed retry true 'Falha ao instalar o Agent. A instalação anterior, se havia, foi preservada.'
    inspect_agent
    [[ $agent_state == current ]] || { agent_state=failed; finish error verify_failed retry true "A release $agent_tag do Agent não foi confirmada após a instalação."; }
    [[ $was == missing ]] && agent_state=installed || agent_state=updated
  fi
  if [[ $mode == completo && $desktop_state != current ]]; then install_desktop; fi
fi

# --- Conexão: lida no mm; só a pessoa troca de conta ---
if [[ $mode == agente ]]; then
  [[ -z $check ]] || finish installed installed none false 'Agent já instalado e conferido.'
  finish installed installed none false 'Agent instalado. Abra um novo terminal e execute agent; configure seu provedor de IA no primeiro uso.'
fi
if ! read_connection; then
  if [[ -z $check && $interactive == 1 ]]; then
    say 'Entre na sua conta no navegador que vai abrir.'
    if "$mm" login --site "$site" </dev/tty >&2; then
      read_connection || { conn_state=login_failed; finish action_required login_failed login true 'Não foi possível confirmar a entrada. Execute novamente.'; }
      for _ in 1 2 3 4; do
        [[ $conn_outcome == pending ]] || break
        sleep 5
        read_connection || break
      done
    else
      conn_state=login_failed
      finish action_required login_failed login true 'A entrada não foi concluída. Execute novamente quando quiser entrar.'
    fi
  else
    finish action_required login_required login false 'Instalação conferida. Falta entrar na sua conta Megamind.'
  fi
fi
conclude
