CREATE TABLE IF NOT EXISTS accounts (
 id TEXT PRIMARY KEY, email TEXT UNIQUE NOT NULL, name TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS companies (
 slug TEXT PRIMARY KEY, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('pending','active','deleting','deleted')),
 origin TEXT NOT NULL, api_prefix TEXT NOT NULL, registration_secret TEXT NOT NULL,
 generation INTEGER NOT NULL DEFAULT 1, verify_at INTEGER NOT NULL,
 last_health INTEGER
);
CREATE TABLE IF NOT EXISTS memberships (
 company TEXT NOT NULL REFERENCES companies, account TEXT NOT NULL REFERENCES accounts,
 role TEXT NOT NULL CHECK(role IN ('owner','creator')), joined INTEGER NOT NULL,
 rev INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('active','removed')),
 PRIMARY KEY(company,account)
);
CREATE TABLE IF NOT EXISTS jobs (
 id TEXT PRIMARY KEY, company TEXT NOT NULL REFERENCES companies, kind TEXT NOT NULL,
 state TEXT NOT NULL, step TEXT NOT NULL, error TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS invites (
 id TEXT PRIMARY KEY, code_hash TEXT UNIQUE NOT NULL, company TEXT NOT NULL REFERENCES companies,
 inviter TEXT NOT NULL REFERENCES accounts, email TEXT NOT NULL, role TEXT NOT NULL,
 expires_at INTEGER NOT NULL, used_at INTEGER, revoked INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS login_codes (
 txn TEXT PRIMARY KEY, email TEXT NOT NULL, code_hash TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS login_attempts (
 txn TEXT PRIMARY KEY REFERENCES login_codes ON DELETE CASCADE, attempts INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS login_limits (
 kind TEXT NOT NULL, email TEXT NOT NULL, ip TEXT NOT NULL, at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS login_email ON login_limits(kind,email,at);
CREATE INDEX IF NOT EXISTS login_ip ON login_limits(kind,ip,at);
CREATE INDEX IF NOT EXISTS login_age ON login_limits(at);
CREATE TABLE IF NOT EXISTS browser_sessions (
 hash TEXT PRIMARY KEY, account TEXT NOT NULL REFERENCES accounts, expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS auth_codes (
 hash TEXT PRIMARY KEY, account TEXT NOT NULL REFERENCES accounts, client TEXT NOT NULL,
 redirect TEXT NOT NULL, challenge TEXT NOT NULL, nonce TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS families (
 id TEXT PRIMARY KEY, account TEXT NOT NULL REFERENCES accounts, client TEXT NOT NULL,
 revoked INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS refresh_tokens (
 hash TEXT PRIMARY KEY, family TEXT NOT NULL REFERENCES families, expires_at INTEGER NOT NULL,
 spent INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS one_live_refresh ON refresh_tokens(family) WHERE spent=0;
CREATE TABLE IF NOT EXISTS access_tokens (
 hash TEXT PRIMARY KEY, family TEXT NOT NULL REFERENCES families, expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS deliveries (
 id TEXT PRIMARY KEY, company TEXT NOT NULL REFERENCES companies, account TEXT NOT NULL,
 kind TEXT NOT NULL, rev INTEGER NOT NULL DEFAULT 0, body TEXT NOT NULL DEFAULT '',
 due INTEGER, attempts INTEGER NOT NULL DEFAULT 0, link_required INTEGER NOT NULL DEFAULT 0,
 removal INTEGER NOT NULL DEFAULT 0,
 last_ts INTEGER NOT NULL DEFAULT 0, clock_offset INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS deliveries_due ON deliveries(due);
CREATE UNIQUE INDEX IF NOT EXISTS delivery_revision ON deliveries(company,account,rev) WHERE kind='member';
CREATE TABLE IF NOT EXISTS logout_clock (
 company TEXT NOT NULL, account TEXT NOT NULL, ts INTEGER NOT NULL, PRIMARY KEY(company,account)
);

-- Retire any credentials issued to relying parties by older versions. This
-- runs on every start: it must spare every client that renews today (the app
-- and the broker, see renewableClient), or each deploy unlinks the Duet.
UPDATE families SET revoked=1 WHERE client NOT IN ('megamind-app','megamind-broker') AND revoked=0;

CREATE TABLE IF NOT EXISTS account_sessions (
 account TEXT PRIMARY KEY REFERENCES accounts, generation INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS hub_replacements (
 company TEXT PRIMARY KEY REFERENCES companies, origin TEXT NOT NULL, api_prefix TEXT NOT NULL,
 registration_secret TEXT NOT NULL, job TEXT NOT NULL REFERENCES jobs
);

CREATE TABLE IF NOT EXISTS company_github (
 company TEXT PRIMARY KEY REFERENCES companies, org TEXT NOT NULL, org_id INTEGER NOT NULL,
 installation_id INTEGER NOT NULL, connected_by TEXT NOT NULL REFERENCES accounts,
 connected_at INTEGER NOT NULL, rev INTEGER NOT NULL
);
DROP INDEX IF EXISTS company_github_installation;
CREATE UNIQUE INDEX IF NOT EXISTS company_github_installation_unique ON company_github(installation_id);
CREATE UNIQUE INDEX IF NOT EXISTS company_github_org_unique ON company_github(org_id);
CREATE INDEX IF NOT EXISTS memberships_account_state ON memberships(account, state);
CREATE TABLE IF NOT EXISTS authorize_consents (
 hash TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES browser_sessions(hash) ON DELETE CASCADE,
 account TEXT NOT NULL REFERENCES accounts, client TEXT NOT NULL, redirect TEXT NOT NULL,
 state TEXT NOT NULL, nonce TEXT NOT NULL, challenge TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS authorize_consents_expiry ON authorize_consents(expires_at);
CREATE TABLE IF NOT EXISTS github_revisions (
 company TEXT PRIMARY KEY REFERENCES companies, rev INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS github_refresh (
 company TEXT PRIMARY KEY REFERENCES company_github(company) ON DELETE CASCADE, due INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS github_states (
 hash TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES browser_sessions(hash) ON DELETE CASCADE,
 company TEXT NOT NULL REFERENCES companies, generation INTEGER NOT NULL, rev INTEGER NOT NULL,
 stage TEXT NOT NULL, expires_at INTEGER NOT NULL, data TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS github_states_expiry ON github_states(expires_at);
-- The current Connect attempt per browser session and company. Every state
-- carries its attempt; a step of an older attempt can neither issue the next
-- state nor commit a connection.
CREATE TABLE IF NOT EXISTS github_attempts (
 session TEXT NOT NULL REFERENCES browser_sessions(hash) ON DELETE CASCADE,
 company TEXT NOT NULL REFERENCES companies, attempt TEXT NOT NULL, expires_at INTEGER NOT NULL,
 PRIMARY KEY(session, company)
);

CREATE TABLE IF NOT EXISTS github_webhook_deliveries (
 hash TEXT PRIMARY KEY, delivery TEXT UNIQUE, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS github_webhook_deliveries_expiry ON github_webhook_deliveries(expires_at);

-- Delivery metadata only. Never retain an invite link, OTP or webhook body.
CREATE TABLE IF NOT EXISTS mail_receipts (
 ref TEXT PRIMARY KEY, message_hash TEXT NOT NULL, state TEXT NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS mail_receipts_expiry ON mail_receipts(expires_at);
CREATE TABLE IF NOT EXISTS mail_events (
 message_hash TEXT PRIMARY KEY, phase INTEGER NOT NULL, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS mail_events_expiry ON mail_events(expires_at);
CREATE INDEX IF NOT EXISTS invite_recent ON invites(company,expires_at DESC,id DESC);
CREATE INDEX IF NOT EXISTS family_account ON families(account,revoked);
CREATE INDEX IF NOT EXISTS mail_queue ON mail_receipts(state,expires_at);

-- Optional, organization-scoped event sink. Only opaque invitation IDs leave
-- the service. Bind backlog to destination and company, not just current URL.
CREATE TABLE IF NOT EXISTS onboarding_events (
 id TEXT PRIMARY KEY, destination TEXT NOT NULL, company TEXT NOT NULL, invitation TEXT NOT NULL,
 kind TEXT NOT NULL, created INTEGER NOT NULL, due INTEGER, attempts INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL DEFAULT 'pending', expires_at INTEGER NOT NULL,
 UNIQUE(destination,invitation,kind)
);
CREATE INDEX IF NOT EXISTS onboarding_events_due ON onboarding_events(destination,due);
CREATE INDEX IF NOT EXISTS onboarding_events_expiry ON onboarding_events(expires_at);
CREATE INDEX IF NOT EXISTS mail_message ON mail_receipts(message_hash) WHERE message_hash<>'';

-- Durable, bounded retries for invitation email only (never login codes).
-- Metadata only: no address, link, body or provider text. maybe_sent records
-- that an attempt could have reached the transport; with a transport that
-- cannot deduplicate it ends retries. Additive: existing receipts keep working.
CREATE TABLE IF NOT EXISTS mail_outbox (
 ref TEXT PRIMARY KEY, attempts INTEGER NOT NULL DEFAULT 0, due INTEGER NOT NULL,
 transport TEXT NOT NULL DEFAULT '', first_try INTEGER, maybe_sent INTEGER NOT NULL DEFAULT 0,
 reason TEXT NOT NULL DEFAULT '', expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS mail_outbox_expiry ON mail_outbox(expires_at);
CREATE TABLE IF NOT EXISTS personal_devices (
 account TEXT NOT NULL REFERENCES accounts ON DELETE CASCADE, device TEXT NOT NULL, label TEXT NOT NULL,
 seen_at INTEGER NOT NULL, PRIMARY KEY(account,device)
);
CREATE TABLE IF NOT EXISTS personal_sessions (
 account TEXT NOT NULL, device TEXT NOT NULL, session TEXT NOT NULL, harness TEXT NOT NULL,
 label TEXT NOT NULL, cwd TEXT NOT NULL, branch TEXT NOT NULL, state TEXT NOT NULL,
 busy INTEGER NOT NULL, note TEXT NOT NULL, origin TEXT NOT NULL DEFAULT '', last_seen INTEGER NOT NULL,
 PRIMARY KEY(account,session),
 FOREIGN KEY(account,device) REFERENCES personal_devices(account,device) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS personal_sessions_device ON personal_sessions(account,device);
CREATE TABLE IF NOT EXISTS personal_commands (
 id TEXT PRIMARY KEY, account TEXT NOT NULL, device TEXT NOT NULL, kind TEXT NOT NULL,
 session TEXT NOT NULL, args TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('queued','taken','done','failed','expired')),
 result TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
 created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL, done_at INTEGER
);
CREATE INDEX IF NOT EXISTS personal_commands_queue ON personal_commands(account,device,state,created_at);
-- MCP Events of the personal area (personal_events.go): seq is the cursor.
CREATE TABLE IF NOT EXISTS personal_events (
 seq INTEGER PRIMARY KEY AUTOINCREMENT, account TEXT NOT NULL REFERENCES accounts ON DELETE CASCADE,
 at INTEGER NOT NULL, kind TEXT NOT NULL, session TEXT NOT NULL, data TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS personal_events_account ON personal_events(account,seq);
CREATE INDEX IF NOT EXISTS personal_events_session ON personal_events(account,session,kind,seq);
CREATE INDEX IF NOT EXISTS personal_events_at ON personal_events(at);
CREATE TABLE IF NOT EXISTS personal_events_meta (id INTEGER PRIMARY KEY CHECK(id=1), pruned_through INTEGER NOT NULL);
INSERT OR IGNORE INTO personal_events_meta VALUES(1,0);
