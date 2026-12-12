# Company access grants (owner: Gabriel)

A device enrollment is the workload identity, **not** a human login. Trust a hub once per company; do not copy an operator's credentials to every agent. [Anthropic's introduction](https://claude.com/resources/articles/workload-authorization-grant) and [draft-carleton-workload-authz-grant-02](https://www.ietf.org/archive/id/draft-carleton-workload-authz-grant-02.txt) separate identity assertion from resource authorization. For a future OAuth integration: register one tenant issuer, publish verification keys, use immutable subject IDs (not labels), a short-lived audience-bound signed assertion, replay detection, a narrow resource token and no refresh token. The SSH implementation is analogous, **not** a JWT/WAG implementation: the hub attests a device key, the host decides what its principal may do.

## Inventory and disposition (kinds and systems only)

| Kind / target | Hub trust material; target-side change |
|---|---|
| SSH key or shared/recovery password — ARCA and Omni VMs (arca, garime, megamind-cloud as applicable) | Per-company SSH user CA; restricted OS accounts accept only their target/role principal. Move rescue/root access to human break-glass, never grant root by default. |
| Web administration — Coolify; project API / console / rescue — Hetzner | Do not give an agent a console password, browser cookie, or a long-lived API token. Create a dedicated project/service identity on each provider. Where token exchange is unavailable, a hub-side broker holds the least-privileged upstream token in a secret store, verifies a fresh device grant **on each allowed operation**, checks project and action, performs only that action and records its upstream request ID. Console and rescue remain human-only. |
| Omni provider administration (Oracle VM/firewall), GoDaddy DNS automation | Use provider IAM workload federation when available; otherwise the same action broker, scoped to one project/zone and named operations. Keep deployment, firewall and DNS mutation behind human approval. Hub holds issuer key or scoped provider credential, never account-wide secrets in the skill. |
| Application admin — Omni Mainframe/PocketBase; application API tokens | Use enrolled-device routes and application roles, add narrow server-side operations where missing. Keep superuser/recovery outside the agent path. For legacy APIs use operation broker as above; separate operator and service identities. |
| Service/database and backup access — Omni PostgreSQL, Redis, Evolution API/webhooks and application backups; Resend/SMTP | Do not hand out service env files. DB broker with restricted role-creation authority can mint ephemeral read roles with expiry and terminate sessions on cutoff; for Redis/Evolution/backup/Resend prefer a broker exposing named checks/jobs with service-specific ACLs, no arbitrary query, mail relay, or backup download. Application runtime secrets stay in their deployment store; no hub copy needed for jobs invoked through a scoped service identity. |

GitHub-backed device/owner membership is an identity input, not an SSH credential. For repository API access use a GitHub App installation with per-repo permissions and an operation broker; keep its signing key hub-side.

Only SSH is implemented here. Other rows describe migrations, not claims about installed federation. No material from a shared login file belongs in the served skill. Inventory is not authorization. For **each row**: record grant ID, tenant, immutable owner/device/agent/session, resource, scope, decision, issue and expiry; correlate use at the target (SSH key ID/serial or provider operation ID). Do not log request headers, assertion/token/cert bodies, commands containing secrets, or secret values. Revoking an enrollment blocks new grants; previously issued offline tokens work until expiry. Terminate established shells/DB sessions separately. For immediate SSH refusal distribute a KRL for the serial(s). Distinct agents needing independent cutoff **must have distinct enrollments and private keys**: sessions on one device are attribution, not cryptographic isolation.

## Implemented interface

1. An ordinary enrolled device registers its public key via `PUT /devices/ssh-key` and opens a session with `hello`. Browser/OAuth tokens cannot request certificates. The owner configures `MEGAMIND_SSH_GRANTS` in the hub process environment, for example `{"sandbox":{"user":["DEVICE_RECORD_ID"]}}`. No default targets; an enrollment must be explicitly listed under the owner's **current** hub role (`user` or `admin`, never `readonly`). The resulting single principal is `mm:sandbox:user`. Resource names must be unique per trust domain. Do not configure two independent hosts to accept the same principal. A human reviews the OS privileges of the account (including groups, sudo and Docker access) separately.
2. Via the mm account-bound hub proxy: `POST /hub/{company}/devices/ssh-cert` with JSON `{"target":"sandbox","session_id":"<own live session UUID>"}`. mm injects the enrollment bearer as for `/devices/ssh-profile`. Direct hub prefix: `/api/{tenant}`. The response fields are `certificate` (OpenSSH authorized-key format), `serial`, `expires_unix`. Consume the cert locally, e.g. as SSH `CertificateFile` with the registered `IdentityFile`; **never** put responses into chat/tool transcripts. No new MCP tool, CLI, refresh token, PTY, forwarding, caller-selected user or principal. Certs authorize noninteractive commands with all the OS permissions of the target account; use a forced command or restricted service where a shell is too powerful.
3. `GET /devices/ssh-ca` returns only `public_key`. Pin the fingerprint using a trusted independent hub-admin channel. Ed25519 seed under the data volume's `ssh-issuer/` (0700 directory, 0600 key); excluded from PocketBase backup/restore. Protect the volume and take a separate encrypted offline backup with restricted recovery access. Do not serve the data directory, place it in a skill, share a volume between companies or clone it to another issuer. On rollback of the audit DB, **rotate to a fresh CA before resuming grants**, so serials never repeat under a trusted key; rotate target trust out of band. On issuer compromise, remove that CA from all targets immediately; device revoke alone is insufficient.
4. Successful authorization, registered key lookup and audit insertion share a DB transaction; a certificate leaves the hub only after commit. `mm_ssh_issues` is a private SQLite table with monotonically allocated serial, owner, device, agent record ID, session, target/role principal, key and CA fingerprints, issue/expiry (Unix seconds). Export these rows off-host to protected append-only storage for tamper evidence. Target logs of accepted cert authentications can be joined on CA/serial and key ID. Grant issuance is **not** proof of login or of a particular shell command. Default TTL 600 s, capped at device expiry; `MEGAMIND_SSH_GRANT_SECONDS` can shorten it (1–600). Synchronize clocks. Revoke the device from the owner's Devices view, remove stale policy entries. No renewal after revoke; closing a session alone is not device revocation.

## Last switch-over — owner only, not performed

Per host, one at a time. Example for a systemd/OpenSSH Linux host with `ssh.service`, an active `/etc/ssh/sshd_config.d/*.conf` Include **before any Match**, and a new dedicated account. Substitute the approved host's unique target and its company's hub API. Use `sshd.service` on distros that name it so. If the config layout, IAM ownership, account policy or console recovery is unknown, stop. Keep an authenticated admin shell and provider console open. Verify recovery independently first. Do not use the shared root or Docker admin account as the grant account.

On target as root (set `HUB_API`, `TARGET`, `EXPECTED_FP` first; the fingerprint must come from an independent channel):

```sh
set -eu
: "${HUB_API:?https hub URL including /api/tenant}" "${TARGET:?policy target}" "${EXPECTED_FP:?pinned SHA256 fingerprint}"
acct=mm-grant-user
conf=/etc/ssh/sshd_config.d/15-mm-grants.conf
test ! -e "$conf" && test ! -e /etc/ssh/mm-grants || exit 1
if id "$acct" >/dev/null 2>&1; then exit 1; fi
install -d -m 0755 /etc/ssh/mm-grants
tmp=$(mktemp); trap 'rm -f "$tmp"' EXIT
curl --proto '=https' -fsS "$HUB_API/devices/ssh-ca" | jq -er .public_key >"$tmp"
test "$(ssh-keygen -lf "$tmp" | awk '{print $2}')" = "$EXPECTED_FP"
install -m 0644 "$tmp" /etc/ssh/mm-grants/ca.pub
useradd --create-home --shell /bin/sh --password '*' "$acct"
printf 'mm:%s:user\n' "$TARGET" >"/etc/ssh/mm-grants/$acct"
chmod 0644 "/etc/ssh/mm-grants/$acct"
cat >"$conf" <<'CONFIG'
Match User mm-grant-user
    AuthenticationMethods publickey
    PasswordAuthentication no
    KbdInteractiveAuthentication no
    AuthorizedKeysFile none
    AuthorizedKeysCommand none
    TrustedUserCAKeys /etc/ssh/mm-grants/ca.pub
    AuthorizedPrincipalsFile /etc/ssh/mm-grants/%u
    DisableForwarding yes
    PermitTTY no
    LogLevel VERBOSE
Match all
CONFIG
/usr/sbin/sshd -t
/usr/sbin/sshd -T -C "user=$acct,host=localhost,addr=127.0.0.1" | grep -E '^(trustedusercakeys|authorizedprincipalsfile|authorizedkeysfile|authenticationmethods) '
# Inspect the output for the exact account-scoped settings above. Confirm an
# unrelated admin account's effective config is unchanged before reloading.
systemctl reload ssh.service
```

From a *second* client, with normal host-key verification, set `HOST`, `KEY` and `CERT` to the approved destination and local device identity/cert paths:

```sh
ssh -o BatchMode=yes -o IdentitiesOnly=yes -o ControlMaster=no -o ControlPath=none \
  -i "$KEY" -o CertificateFile="$CERT" "mm-grant-user@$HOST" 'id -un'
```

Expect exactly `mm-grant-user`. Compare `journalctl -u ssh.service --since '10 min ago'` accepted cert ID/serial with `SELECT serial, device, owner, session, agent, principal FROM mm_ssh_issues ORDER BY serial DESC LIMIT 10;` on hub (read-only). Test a cert for the wrong host, then the original expired cert with a **new connection**, both must fail. Revoke a sacrificial enrollment and repeat signing (must fail). Confirm fresh independent break-glass login. **Rollback of additive stage:** `rm -f /etc/ssh/sshd_config.d/15-mm-grants.conf; /usr/sbin/sshd -t && systemctl reload ssh.service`, then retire the new dedicated account and files after draining sessions. Existing people and old authentication remain untouched by that stage.

**Separate final decision:** only after every intended agent and human fallback is tested, stop the legacy key-sync/provisioner for the affected accounts (otherwise keys reappear). Inventory *all* effective auth sources with `sshd -T -C user=ACCOUNT,host=HOST,addr=CLIENT_IP`. Snapshot configuration to restricted recovery storage. For a dedicated legacy agent account to be retired, use `DenyUsers ACCOUNT` in a separately reviewed global drop-in rather than editing people's keys in place; `sshd -t && systemctl reload ssh.service`, then verify the old path is refused and grant and recovery paths still work. To roll back that block, remove just that drop-in, validate and reload. Re-enabling a compromised credential is **not** recovery: rotate shared passwords at the source (interactive `passwd ACCOUNT` for a Unix account), invalidate provider/API tokens at their issuers, replace them only for the broker/recovery custodian and purge distributed copies. No generic cross-provider command is safe for that irreversible step. Do not disable password auth globally based on this runbook; provider console and person-specific recovery access need separate review.

For a **confirmed agent-only** legacy account on a host with the Include described above, the final block and its reversal are:

```sh
: "${LEGACY_ACCOUNT:?dedicated, retired agent account only}"
printf '%s\n' "$LEGACY_ACCOUNT" | grep -Eq '^[a-z_][a-z0-9_-]*$'
test "$LEGACY_ACCOUNT" != root && test "$LEGACY_ACCOUNT" != mm-grant-user || exit 1
block=/etc/ssh/sshd_config.d/14-mm-retire-legacy.conf
test ! -e "$block" || exit 1
printf 'DenyUsers %s\n' "$LEGACY_ACCOUNT" >"$block"
/usr/sbin/sshd -t && systemctl reload ssh.service
# Rollback from the retained independent admin session:
# rm -f /etc/ssh/sshd_config.d/14-mm-retire-legacy.conf
# /usr/sbin/sshd -t && systemctl reload ssh.service
```

## Reproduce the SSH proof locally

In a **local** Docker context only (no host mounts):

```sh
printf 'FROM alpine:3.22\nRUN apk add --no-cache openssh-server\n' | docker build -t lts-access-sshd-fixture -
(cd server && MM_TEST_SSHD=1 go test -tags testing ./internal/megamind -run '^TestDeviceSSHGrants$' -count=1)
docker image rm lts-access-sshd-fixture
```

This exercises real enrollment, session ownership, policy, signature, audit serial and revoke checks. OpenSSH parses the returned cert (`ssh-keygen -L` via stdin); a disposable loopback-only sshd refuses a bare key, accepts a command signed by the certified device key, then refuses the same expired cert. No test credential is printed.
