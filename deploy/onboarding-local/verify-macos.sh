#!/bin/bash
# Opt-in native installation from the local HTTPS lab. Run as a normal user.
set -euo pipefail
[[ $(uname -sm) == 'Darwin arm64' && $EUID != 0 && -x /usr/bin/sandbox-exec ]] || exit 2
if [[ -e /Applications/Megamind.app ]]; then
  echo 'Use a test Mac without a system-wide Megamind.app.' >&2
  exit 2
fi
umask 077
stage=${STAGE_DIR:-$HOME/.local/state/megamind-onboarding-stage}
lab=$(mktemp -d /private/tmp/mm-onboarding.XXXXXXXX)
trap 'rm -rf -- "$lab"' EXIT
cd "$lab"
mkdir -p home/.local/bin tmp
cat /etc/ssl/cert.pem "$stage/ca.crt" > roots.pem
curl -qfsS --cacert "$stage/ca.crt" --max-time 10 https://localhost:18443/baixar/completo/megamind.sh -o full.sh
# Run only the real install phase. Never open a browser, switch accounts or
# sign into a live service. Fail closed if the installer layout changes.
grep -Fqx "  status=\$(mm status --json) || fail 'Confira o serviço com mm status.'" full.sh
sed '/^  status=\$(mm status --json)/,$d' full.sh > install.sh
! grep -q 'mm login' install.sh || exit 1
printf '  mm version\nfi\n' >> install.sh
bash -n install.sh
cat > staging.sb <<'PROFILE'
(version 1)
(allow default)
(deny file-write*)
(allow file-write* (subpath (param "LAB")) (literal "/dev/null") (literal "/dev/tty"))
(deny process-exec (literal "/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister"))
(deny file-read* (subpath (param "ORIGINAL_HOME")))
PROFILE
# Darwin mktemp -d can ignore TMPDIR. Keep scratch files inside the sandbox.
cat > home/.local/bin/mktemp <<'TEMP'
#!/bin/bash
if [[ $# == 1 && $1 == -d ]]; then exec /usr/bin/mktemp -d "$HOME/../tmp/tmp.XXXXXXXX"; fi
exec /usr/bin/mktemp "$@"
TEMP
chmod +x home/.local/bin/mktemp
isolated() {
  # Node checks inherited descriptors. A caller's log file may be outside the
  # sandbox, so give children only descriptors that belong to this lab.
  local result=0
  env -i HOME="$lab/home" TMPDIR="$lab/tmp/" PATH="$lab/home/.local/bin:/usr/bin:/bin:/usr/sbin:/sbin" \
    MM_NO_AUTOSTART=1 CURL_CA_BUNDLE="$lab/roots.pem" \
    /usr/bin/sandbox-exec -D LAB="$lab" -D ORIGINAL_HOME="$HOME" -f "$lab/staging.sb" "$@" \
    </dev/null >"$lab/phase.log" 2>&1 || result=$?
  cat "$lab/phase.log"
  return "$result"
}
time isolated /bin/bash "$lab/install.sh"
/usr/bin/codesign --verify --deep --strict "$lab/home/Applications/Megamind.app"
isolated "$lab/home/.local/bin/agent" --version
isolated "$lab/home/.local/bin/hc" --version
time isolated /bin/bash "$lab/install.sh" > rerun.log
if grep -q 'Baixando' rerun.log; then echo 'Unexpected duplicate download' >&2; exit 1; fi
