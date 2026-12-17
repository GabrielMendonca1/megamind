#!/usr/bin/env bash
# Megamind for Apple Silicon. Run as your own user, without sudo.
set -euo pipefail
fail() { printf 'Megamind: %s\n' "$*" >&2; exit 1; }
[[ $(uname -s) == Darwin && $(uname -m) == arm64 ]] || fail 'Use macOS Apple Silicon com Terminal nativo.'
[[ $EUID != 0 ]] || fail 'Execute sem sudo.'
site='@SITE@'
mode='@MODE@'
export PATH="$HOME/.local/bin:$PATH"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fetch() {
  printf 'Baixando %s…\n' "$1"
  curl -qfsSL --proto '=https' --proto-redir '=https' --retry 2 --max-time 90 "$2" -o "$work/$1.sh"
  local digest
  digest=$(shasum -a 256 "$work/$1.sh")
  [[ ${digest%% *} == "$3" ]] || fail "Integridade de $1 não confirmada. Baixe o instalador novamente."
}
if [[ $mode != agente ]]; then
  if ! command -v mm >/dev/null; then
    fetch mm "$site/install.sh" '@MM_SHA@'
    /bin/sh "$work/mm.sh"
  fi
  command -v mm >/dev/null || fail 'mm não encontrado. Reabra o terminal e tente de novo.'
fi
if ! command -v agent >/dev/null; then
  fetch agent 'https://github.com/GabrielMendonca1/agent/releases/download/@AGENT_TAG@/install.sh' '@AGENT_SHA@'
  AGENT_VERSION='@AGENT_TAG@' /bin/bash "$work/agent.sh"
fi
command -v agent >/dev/null || fail 'Agent não encontrado no PATH. Verifique o perfil local.'
if [[ $mode == completo && ! -d $HOME/Applications/Megamind.app && ! -d /Applications/Megamind.app ]]; then
  fetch desktop '@DESKTOP@' '@DESKTOP_SHA@'
  HERDR_RELEASES_URL="$site/app-releases" /bin/bash "$work/desktop.sh"
  [[ -d $HOME/Applications/Megamind.app || -d /Applications/Megamind.app ]] || fail 'Confira a instalação em Aplicativos.'
fi
if [[ $mode != agente ]]; then
  status=$(mm status --json) || fail 'Confira o serviço com mm status.'
  grep -Eq '"signed_in"[[:space:]]*:[[:space:]]*(true|false)' <<<"$status" || fail 'Atualize o mm e tente novamente.'
  if grep -Eq '"signed_in"[[:space:]]*:[[:space:]]*true' <<<"$status"; then
    current_site=$(printf '%s' "$status" | /usr/bin/plutil -extract status.site raw -o - - 2>/dev/null || true)
    [[ -z $current_site || $current_site == "$site" ]] || fail 'O mm já está conectado a outro site. Sessão preservada; confira mm status.'
    echo 'Sessão preservada. Confira sua conta com mm status.'
  else
    mm login --site "$site"
  fi
  mm companies
fi
printf '%s\n' 'Abra um novo terminal e execute agent. Configure seu provedor de IA no primeiro uso.'
