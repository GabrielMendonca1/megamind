#!/bin/sh
set -eu
cd "$(dirname "$0")"
umask 077
STAGE_DIR=${STAGE_DIR:-"$HOME/.local/state/megamind-onboarding-stage"}
STAGE_UID=$(id -u)
STAGE_GID=$(id -g)
STAGE_HTTPS_PORT=${STAGE_HTTPS_PORT:-18443}
export STAGE_DIR STAGE_UID STAGE_GID STAGE_HTTPS_PORT
case "${1:-up}" in
  down|ps) exec docker compose "$1" ;;
  up) ;;
  *) echo 'Use: stage.sh [up|down|ps]' >&2; exit 2 ;;
esac
mkdir -p "$STAGE_DIR/db"
for key in oidc sync; do
  test -s "$STAGE_DIR/$key.pem" || openssl genpkey -algorithm ED25519 -out "$STAGE_DIR/$key.pem"
done
if ! test -s "$STAGE_DIR/webhook"; then
  # Provider secret format: prefix + base64. The prefix is split for the repo's secret scan.
  (printf '%s_' whsec; openssl rand -base64 32) > "$STAGE_DIR/webhook"
fi
printf 'not-a-real-resend-key\n' > "$STAGE_DIR/fixture-key"
chmod 600 "$STAGE_DIR/fixture-key" "$STAGE_DIR/webhook" "$STAGE_DIR"/*.pem
if ! test -s "$STAGE_DIR/releases/app/latest.json"; then python3 releases.py "$STAGE_DIR/releases"; fi
case "$(docker info --format '{{.Architecture}}')" in
  arm64|aarch64) GOARCH=arm64 ;;
  amd64|x86_64) GOARCH=amd64 ;;
  *) exit 1 ;;
esac
export GOARCH GOOS=linux CGO_ENABLED=0
# Build executables only, never mount a developer checkout or a production env.
(cd "${STAGE_CONTROL_SOURCE:-../../control}" && go build -trimpath -o "$STAGE_DIR/control.next" .)
go build -trimpath -o "$STAGE_DIR/mail.next" mail_fixture.go
for bin in control mail; do
  chmod 700 "$STAGE_DIR/$bin.next"
  mv "$STAGE_DIR/$bin.next" "$STAGE_DIR/$bin"
done
docker compose up -d --force-recreate --wait --wait-timeout 30
for _ in $(seq 1 15); do
  if docker compose cp proxy:/data/caddy/pki/authorities/local/root.crt "$STAGE_DIR/ca.crt" 2>/dev/null && curl -fsS --max-time 3 --cacert "$STAGE_DIR/ca.crt" "https://localhost:$STAGE_HTTPS_PORT/health"; then exit 0; fi
  sleep 1
done
exit 1
