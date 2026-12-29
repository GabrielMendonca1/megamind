#!/bin/sh
# Regression checks that need no release or signing keys.
set -eu
cd "$(dirname "$0")/.."
node_dir=$PWD
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir "$work/bin" "$work/home"
export HOME="$work/home" MM_REVIEW_ROOT="$work" MM_REVIEW_PIN="$node_dir/release/key.pub.pem"
PATH="$work/bin:$PATH"; export PATH
cat > "$work/bin/uname" <<'SH'
#!/bin/sh
touch "$MM_REVIEW_ROOT/installer-ran"
case "$1" in -s) echo "${MM_REVIEW_OS:-Darwin}";; -m) echo "${MM_REVIEW_ARCH:-arm64}";; esac
SH
chmod +x "$work/bin/uname"
# Test all truncations near the end, including after the bare word `main`.
# Once the final closing brace is present, the shell program is complete.
installer=install/install.sh
size=$(wc -c < "$installer")
tail_size=$(tail -n 3 "$installer" | wc -c)
end=$((size - 1))
if [ "$(tail -n 1 "$installer")" = '}' ]; then end=$((size - 2)); fi
for offset in $(awk -v start="$((size - tail_size))" -v end="$end" 'BEGIN {for(i=start;i<=end;i++)print i}'); do
  head -c "$offset" "$installer" > "$work/truncated.sh"
  if sh "$work/truncated.sh" >/dev/null 2>&1 || [ -e "$work/installer-ran" ]; then
    echo "partial installer executed at byte $offset" >&2; exit 1
  fi
  if sh -n "$work/truncated.sh" >/dev/null 2>&1; then
    echo "partial installer parsed at byte $offset" >&2; exit 1
  fi
done
cat > "$work/bin/openssl" <<'SH'
#!/bin/sh
# Model a key whose derived **public** key is exactly the production pin.
cat "$MM_REVIEW_PIN"
SH
cat > "$work/bin/go" <<'SH'
#!/bin/sh
touch "$MM_REVIEW_ROOT/compiled"
exit 1
SH
chmod +x "$work/bin/openssl" "$work/bin/go"
: > "$work/fixture.key"
for signing in '' "$work/fixture.key"; do
  if MM_TAGS=testing MM_RELEASE_KEY="$work/fixture.key" MM_SIGNING_KEY="$signing" MM_RELEASES_OUT="$work/out" sh release.sh 1.2.3 >/dev/null 2>&1; then
    echo 'unexpected testing release' >&2; exit 1
  fi
  [ ! -e "$work/compiled" ] || { echo 'testing release reached build without a distinct fixture key' >&2; exit 1; }
done

# A linked worktree has a .git file, not a .git directory. Never trust
# metadata inferred from a parent checkout or reach the compiler here.
mkdir -p "$work/linked/node"
cp release.sh "$work/linked/node/"
printf 'gitdir: /unused\n' > "$work/linked/.git"
if MM_TAGS='' MM_SIGNING_KEY="$work/fixture.key" sh "$work/linked/node/release.sh" 1.2.3 >"$work/log" 2>&1; then
  echo 'linked worktree accepted for production' >&2; exit 1
fi
grep -Fq 'standalone Git clone' "$work/log"
[ ! -e "$work/compiled" ]

# Stub the network and signature verifier to isolate checksum/promotion behavior.
cat > "$work/bin/curl" <<'SH'
#!/bin/sh
[ "$1" = -q ] || exit 1
while [ "$#" -gt 1 ]; do
  if [ "$1" = -o ]; then out=$2; shift; fi
  shift
done
case "$1" in
  */SHA256SUMS) printf 'version %s\nchannel testing\n%s\n' "${MM_REVIEW_SIGNED:-1.2.3}" "$MM_REVIEW_ENTRY" > "$out";;
  *) printf '#!/bin/sh\necho \047"hub_proxy_v1"\047\n' > "$out";;
esac
printf '%s' "${MM_REVIEW_HTTP_STATUS:-200}"
SH
cat > "$work/bin/shasum" <<'SH'
#!/bin/sh
case "$MM_REVIEW_DIGEST" in
    fail) printf '%s  fixture\n' "$MM_REVIEW_HASH"; exit 1;;
    staged) case "$3" in */.mm.*) echo 'wrong  fixture'; exit 0;; esac;;
esac
printf '%s  fixture\n' "$MM_REVIEW_HASH"
SH
cp "$work/bin/shasum" "$work/bin/sha256sum"
sed -i.bak 's/case "$3" in/case "$1" in/' "$work/bin/sha256sum"; rm "$work/bin/sha256sum.bak"
chmod +x "$work/bin/curl" "$work/bin/shasum" "$work/bin/sha256sum"
export MM_BASE_URL=http://127.0.0.1:9999 MM_NO_AUTOSTART=1 MM_TEST_PUBLIC_KEY="$MM_REVIEW_PIN" MM_VERSION=1.2.3
MM_REVIEW_HASH=$(printf '%064d' 0); export MM_REVIEW_HASH
for system in Darwin:arm64:mm-darwin-arm64 Linux:aarch64:mm-linux-arm64 Linux:x86_64:mm-linux-amd64; do
MM_REVIEW_OS=${system%%:*}; asset=${system##*:}; MM_REVIEW_ARCH=${system#*:}; MM_REVIEW_ARCH=${MM_REVIEW_ARCH%:*}
export MM_REVIEW_OS MM_REVIEW_ARCH
for scenario in missing malformed digest_failure staged_tampering redirect other_version; do
  MM_REVIEW_ENTRY="$MM_REVIEW_HASH  $asset"; MM_REVIEW_DIGEST=normal; MM_REVIEW_HTTP_STATUS=200; MM_REVIEW_SIGNED=1.2.3
  case "$scenario" in
    missing) MM_REVIEW_ENTRY='';;
    malformed) MM_REVIEW_ENTRY="nothash  $asset";;
    digest_failure) MM_REVIEW_DIGEST=fail;;
    staged_tampering) MM_REVIEW_DIGEST=staged;;
    redirect) MM_REVIEW_HTTP_STATUS=302;;
    other_version) MM_REVIEW_SIGNED=1.2.2;;
  esac
  export MM_REVIEW_ENTRY MM_REVIEW_DIGEST MM_REVIEW_HTTP_STATUS MM_REVIEW_SIGNED
  if sh install/install.sh >/dev/null 2>&1 || [ -e "$HOME/.local/bin/mm" ]; then
    echo "installer accepted $scenario on $system" >&2; exit 1
  fi
done
done
MM_REVIEW_OS=Darwin MM_REVIEW_ARCH=arm64

# An installer a server offers leaves its address in the LaunchAgent, so
# "mm login" needs none. The project's own knows no server and names none.
cat > "$work/bin/launchctl" <<'SH'
#!/bin/sh
[ "$1" != print ]
SH
chmod +x "$work/bin/launchctl"
MM_REVIEW_ENTRY="$MM_REVIEW_HASH  mm-darwin-arm64"; MM_REVIEW_DIGEST=normal; MM_REVIEW_HTTP_STATUS=200; MM_REVIEW_SIGNED=1.2.3
sed "s|'' # MM_SERVER|'https://megamind.acme.test' # MM_SERVER|" install/install.sh > "$work/from-server.sh"
unset MEGAMIND_DIRECTORY_URL
plist="$HOME/Library/LaunchAgents/br.com.ogtecnologia.megamind.mm.plist"
for script in "$work/from-server.sh" install/install.sh; do
  said=$(MM_NO_AUTOSTART=0 MEGAMIND_HOME="$work/state" MEGAMIND_TEST_CA=unused sh "$script") || { echo "$script failed" >&2; exit 1; }
  if [ "$script" = install/install.sh ]; then
    ! grep -q MEGAMIND_DIRECTORY_URL "$plist" || { echo 'the installer assumes a server' >&2; exit 1; }
  else
    grep -q '<key>MEGAMIND_DIRECTORY_URL</key><string>https://megamind.acme.test</string>' "$plist" &&
      printf '%s' "$said" | grep -q 'mm login https://megamind.acme.test' || { echo 'the server is not left in mm' >&2; exit 1; }
  fi
done

# An upgrade ends with launchd running the new definition, or fails and leaves
# the old one in place, so that the next try sees the difference again. This
# launchctl keeps a job as launchd does: bootout returns before the job is
# gone, and bootstrap over a job still there fails with 37.
cat > "$work/bin/launchctl" <<'SH'
#!/bin/sh
job="$MM_REVIEW_ROOT/job"; leaving="$MM_REVIEW_ROOT/leaving"
case "$1" in
  print)
    if [ -e "$leaving" ]; then
      left=$(($(cat "$leaving") - 1))
      if [ "$left" -le 0 ]; then rm -f "$leaving" "$job"; else echo "$left" > "$leaving"; fi
    fi
    [ -e "$job" ];;
  bootout)
    [ -z "${MM_REVIEW_STUCK:-}" ] || exit 5
    echo 3 > "$leaving";;
  bootstrap)
    if [ -e "$job" ]; then exit 37; fi
    cp "$3" "$job";;
  kickstart) [ -e "$job" ];;
  *) exit 64;;
esac
SH
cat > "$work/bin/sleep" <<'SH'
#!/bin/sh
SH
chmod +x "$work/bin/sleep"
upgrade() { MM_NO_AUTOSTART=0 MEGAMIND_HOME="$work/state" MEGAMIND_TEST_CA=unused sh install/install.sh >/dev/null 2>&1; }
old_job() { printf 'the old definition\n' | tee "$plist" > "$work/job"; rm -f "$work/leaving"; }
rm -f "$plist" "$work/job"
upgrade && cmp -s "$plist" "$work/job" || { echo 'a first install does not start mm' >&2; exit 1; }
upgrade && cmp -s "$plist" "$work/job" || { echo 'installing again does not keep mm running' >&2; exit 1; }
old_job
upgrade || { echo 'an upgrade fails while launchd unloads the old mm' >&2; exit 1; }
if grep -q 'the old definition' "$work/job" || ! cmp -s "$plist" "$work/job"; then
  echo 'after an upgrade launchd runs the old mm' >&2; exit 1
fi
old_job
if (export MM_REVIEW_STUCK=1; upgrade); then echo 'an upgrade that cannot unload the old mm says it worked' >&2; exit 1; fi
grep -q 'the old definition' "$plist" || { echo 'a failed upgrade hides from the next one' >&2; exit 1; }
upgrade && cmp -s "$plist" "$work/job" || { echo 'the next try does not finish a failed upgrade' >&2; exit 1; }
# On Linux the same lands in a unit of the person's own systemd. A restart of mm
# must not end the Agents it started, and mm must outlive the login.
cat > "$work/bin/systemctl" <<'SH'
#!/bin/sh
echo "systemctl $*" >> "$MM_REVIEW_ROOT/systemd"
[ -z "${MM_REVIEW_NO_SYSTEMD:-}" ]
SH
sed 's/systemctl/loginctl/' "$work/bin/systemctl" > "$work/bin/loginctl"
chmod +x "$work/bin/systemctl" "$work/bin/loginctl"
MM_REVIEW_OS=Linux MM_REVIEW_ARCH=aarch64 MM_REVIEW_ENTRY="$MM_REVIEW_HASH  mm-linux-arm64"
HOME="$work/a \"b\" 5% \$c"; mkdir "$HOME"
unit="$HOME/.config/systemd/user/megamind-mm.service"
said=$(MM_NO_AUTOSTART=0 MEGAMIND_HOME="$work/state" MEGAMIND_TEST_CA=unused sh "$work/from-server.sh") || { echo 'the Linux installer failed' >&2; exit 1; }
for line in "ExecStart=\"$work/a \\\"b\\\" 5%% \$\$c/.local/bin/mm\" daemon" 'KillMode=process' 'Restart=always' 'WantedBy=default.target' \
  'Environment="MEGAMIND_DIRECTORY_URL=https://megamind.acme.test"'; do
  grep -Fxq "$line" "$unit" || { echo "the unit lacks: $line" >&2; cat "$unit" >&2; exit 1; }
done
grep -Fxq "loginctl enable-linger $(id -un)" "$work/systemd" && grep -Fxq 'systemctl --user restart megamind-mm.service' "$work/systemd" &&
  printf '%s' "$said" | grep -q 'mm login https://megamind.acme.test' && [ -f "$HOME/.profile" ] ||
  { echo 'the Linux installer did not start mm' >&2; exit 1; }
if MM_REVIEW_NO_SYSTEMD=1 MM_NO_AUTOSTART=0 MEGAMIND_HOME="$work/state" MEGAMIND_TEST_CA=unused sh "$work/from-server.sh" >/dev/null 2>&1; then
  echo 'the installer hides that mm does not start by itself' >&2; exit 1
fi

# The Windows installer must edit the user Path in the registry, unexpanded and
# as REG_EXPAND_SZ. The .NET environment API expands %VAR% and stores REG_SZ.
ps1=install/install.ps1
if grep -n -i -E "(Get|Set)EnvironmentVariable\([[:space:]]*['\"]Path['\"]" "$ps1" >&2; then
  echo 'install.ps1 reads or writes Path through the environment API' >&2; exit 1
fi
grep -q "OpenSubKey('Environment', \$true)" "$ps1" || { echo 'install.ps1 does not open HKCU\Environment for writing' >&2; exit 1; }
grep -q "GetValue('Path', '', \[Microsoft.Win32.RegistryValueOptions\]::DoNotExpandEnvironmentNames)" "$ps1" ||
  { echo 'install.ps1 does not read the user Path unexpanded' >&2; exit 1; }
for line in "\$server = '' # MM_SERVER" 'if (\$server) { \$script .*MEGAMIND_DIRECTORY_URL'; do
  grep -q "$line" "$ps1" || { echo "install.ps1 lost: $line" >&2; exit 1; }
done
grep -q "SetValue('Path', \$newPath, \[Microsoft.Win32.RegistryValueKind\]::ExpandString)" "$ps1" ||
  { echo 'install.ps1 does not write the user Path as REG_EXPAND_SZ' >&2; exit 1; }
[ "$(grep -c "SetValue('Path'" "$ps1")" = 1 ] || { echo 'install.ps1 writes the user Path more than once' >&2; exit 1; }
if command -v pwsh >/dev/null 2>&1; then
  for f in install/install.ps1 install/smoke.ps1; do
    MM_REVIEW_PS1="$node_dir/$f" pwsh -NoProfile -Command '$e=$null; [void][Management.Automation.Language.Parser]::ParseFile($env:MM_REVIEW_PS1,[ref]$null,[ref]$e); if ($e) { $e | ForEach-Object { [Console]::Error.WriteLine($_.ToString()) }; exit 1 }' ||
      { echo "$f does not parse" >&2; exit 1; }
  done
fi
