#!/usr/bin/env sh
set -eu

cd "$(dirname "$0")"

dev=0
if [ "${1:-}" = "--dev" ]; then
  dev=1
fi

if ! command -v openssl >/dev/null 2>&1; then
  echo "error: openssl is required to generate Ed25519 signing keys" >&2
  exit 1
fi
if ! command -v docker >/dev/null 2>&1; then
  echo "error: docker is required" >&2
  exit 1
fi

# 1. Generate separate Ed25519 keys for OIDC and directory sync (readable by container UID 10001).
mkdir -p keys/retired secrets
umask 077
for name in oidc sync; do
  if [ ! -f "keys/${name}.pem" ]; then
    openssl genpkey -algorithm ED25519 -out "keys/${name}.pem" >/dev/null 2>&1
    chmod 644 "keys/${name}.pem"
    echo "generated keys/${name}.pem"
  fi
done
if [ ! -f secrets/registration-secret ]; then
  : > secrets/registration-secret
  chmod 644 secrets/registration-secret
fi

# Derive standard base64 of the raw 32-byte Ed25519 sync public key (last 32 bytes of SPKI DER).
sync_pub_b64=$(openssl pkey -in keys/sync.pem -pubout -outform DER 2>/dev/null | tail -c 32 | base64 | tr -d '\n')

# 2. Prepare .env
if [ ! -f .env ]; then
  if [ "$dev" -eq 1 ]; then
    cat > .env <<EOF
CONTROL_DOMAIN=megamind.localhost
CONTROL_ISSUER=https://megamind.localhost
HUB_DOMAIN=hub.localhost
HUB_ORIGIN=https://hub.localhost
COMPANY_SLUG=demo
COMPANY_NAME=Demo
CONTROL_FOUNDERS=founder@example.com
MEGAMIND_DIRECTORY_KEY=${sync_pub_b64}
MAIL_TRANSPORT=smtp
SMTP_HOST=mailpit
SMTP_PORT=1025
SMTP_FROM=noreply@example.com
HTTP_PORT=8080
HTTPS_PORT=8443
EOF
    echo "created .env for local --dev smoke test (ports 8080/8443 + Mailpit on 127.0.0.1:8025)"
  else
    echo "error: .env not found. Run: cp .env.example .env && \$EDITOR .env" >&2
    exit 1
  fi
fi

# Inject MEGAMIND_DIRECTORY_KEY if still empty in .env.
if grep -Eq '^MEGAMIND_DIRECTORY_KEY=$' .env; then
  tmp=$(mktemp)
  awk -v k="$sync_pub_b64" '{ if ($0 == "MEGAMIND_DIRECTORY_KEY=") print "MEGAMIND_DIRECTORY_KEY=" k; else print }' .env > "$tmp"
  mv "$tmp" .env
  echo "populated MEGAMIND_DIRECTORY_KEY in .env"
fi

# 3. Build sequentially (avoids OOM on 1-2 GB VPSs) and start the stack
if [ "${MEGAMIND_SKIP_BUILD:-0}" != "1" ]; then
  docker compose build control
  docker compose build hub
fi
if [ "$dev" -eq 1 ]; then
  docker compose --profile dev up -d --no-build
else
  docker compose up -d --no-build
fi

# Read display variables safely without shell-evaluating arbitrary .env syntax
dotenv_get() {
  awk -F= -v k="$1" '$1 == k { sub(/^[^=]*=/, ""); gsub(/^["'\'']|["'\'']$/, ""); print; exit }' .env
}
CONTROL_ISSUER=$(dotenv_get CONTROL_ISSUER)
HUB_ORIGIN=$(dotenv_get HUB_ORIGIN)
COMPANY_SLUG=$(dotenv_get COMPANY_SLUG)
COMPANY_NAME=$(dotenv_get COMPANY_NAME)
CONTROL_FOUNDERS=$(dotenv_get CONTROL_FOUNDERS)

cat <<EOF

Megamind self-host stack is up!
  Control Plane: ${CONTROL_ISSUER}
  Company Hub:   ${HUB_ORIGIN}  (API prefix: /api/${COMPANY_SLUG})

Next steps (first-time setup):
  1. Sign in once at ${CONTROL_ISSUER}/login as ${CONTROL_FOUNDERS}
  2. Register your hub and save the printed registration secret:
       docker compose exec control control company add ${COMPANY_SLUG} ${HUB_ORIGIN} \\
         --founder ${CONTROL_FOUNDERS%%,*} --name "${COMPANY_NAME}" --api-prefix /api/${COMPANY_SLUG}
  3. Paste the printed MEGAMIND_REGISTRATION_SECRET into secrets/registration-secret and restart hub:
       printf '%s' '<secret>' > secrets/registration-secret && docker compose restart hub
  4. Connect your machine:
       mm login --site ${CONTROL_ISSUER}
EOF
