#!/usr/bin/env bash
# Checks a running server from outside, without an account.
#   verify.sh https://megamind.acme.com [company]
set -euo pipefail
base=${1:?usage: verify.sh https://server [company]}
base=${base%/}
company=${2:-}

expect() { # status method path [curl options]
  local want=$1 method=$2 path=$3 got
  shift 3
  got=$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' -X "$method" "$@" "$base$path")
  if [[ $got != "$want" ]]; then
    echo "FAIL $method $path: $got, expected $want" >&2
    exit 1
  fi
  echo "ok   $method $path: $got"
}

expect 200 GET /api/health
expect 200 GET /login
expect 303 GET /app
expect 200 GET /install.sh
expect 200 GET /.well-known/openid-configuration
expect 401 GET /api/me
expect 404 GET /_/ # the database page is never public
if [[ -n $company ]]; then
  expect 200 GET "/api/$company/health"
  expect 401 GET "/api/$company/devices"
  expect 401 POST "/api/$company/mcp" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"ping"}'
  expect 303 GET "/companies/$company/devices"
fi
curl -sS --max-time 20 "$base/api/health"
