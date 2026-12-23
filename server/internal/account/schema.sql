-- server.db: accounts, sign-in, companies, members, invites, personal sessions.
CREATE TABLE IF NOT EXISTS accounts (
 id TEXT PRIMARY KEY, email TEXT UNIQUE NOT NULL, name TEXT NOT NULL DEFAULT '',
 signed_out_at INTEGER NOT NULL DEFAULT 0 -- last sign-out everywhere, in milliseconds
);
CREATE TABLE IF NOT EXISTS companies (
 slug TEXT PRIMARY KEY, name TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('active','closed'))
);
CREATE TABLE IF NOT EXISTS memberships (
 company TEXT NOT NULL REFERENCES companies, account TEXT NOT NULL REFERENCES accounts,
 role TEXT NOT NULL CHECK(role IN ('owner','creator')), joined INTEGER NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('active','removed')),
 PRIMARY KEY(company,account)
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
-- Only of those who set one (password.go).
CREATE TABLE IF NOT EXISTS passwords (
 account TEXT PRIMARY KEY REFERENCES accounts, hash TEXT NOT NULL -- bcrypt
);
-- One-time sign-in links made by the operator.
CREATE TABLE IF NOT EXISTS login_links (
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
 spent INTEGER NOT NULL DEFAULT 0,
 spent_at INTEGER NOT NULL DEFAULT 0 -- rotation time, for the lost-response window
);
CREATE UNIQUE INDEX IF NOT EXISTS one_live_refresh ON refresh_tokens(family) WHERE spent=0;
CREATE TABLE IF NOT EXISTS access_tokens (
 hash TEXT PRIMARY KEY, family TEXT NOT NULL REFERENCES families, expires_at INTEGER NOT NULL
);

-- Personal agents (agents.go): programs that registered themselves to speak MCP
-- with this server, and the connections people approved. A connection is a
-- family with what it may reach. connector: which address it was made for.
CREATE TABLE IF NOT EXISTS agent_clients (
 id TEXT PRIMARY KEY, connector TEXT NOT NULL CHECK(connector IN ('agents','personal')),
 name TEXT NOT NULL, redirects TEXT NOT NULL, -- a JSON list
 refresh INTEGER NOT NULL, created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS agent_connections (
 family TEXT PRIMARY KEY REFERENCES families ON DELETE CASCADE,
 connector TEXT NOT NULL, name TEXT NOT NULL, redirect TEXT NOT NULL,
 code TEXT NOT NULL,       -- hash of the one code that opens it
 companies TEXT NOT NULL,  -- a JSON list of slugs
 later INTEGER NOT NULL,   -- also the companies joined after connected_at
 personal INTEGER NOT NULL, machines INTEGER NOT NULL,
 connected_at INTEGER NOT NULL, used_at INTEGER NOT NULL DEFAULT 0, expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS agent_connections_code ON agent_connections(code);
CREATE INDEX IF NOT EXISTS families_client ON families(client);
-- Webhooks of MCP Events (agents_webhook.go).
CREATE TABLE IF NOT EXISTS webhook_subs (
 id TEXT PRIMARY KEY, connection TEXT NOT NULL REFERENCES families ON DELETE CASCADE,
 url TEXT NOT NULL, name TEXT NOT NULL, args TEXT NOT NULL, secret BLOB NOT NULL, old_secret BLOB, rotated_at INTEGER NOT NULL DEFAULT 0,
 cursor TEXT NOT NULL DEFAULT '', expires_at INTEGER NOT NULL, active INTEGER NOT NULL DEFAULT 1,
 last_delivery INTEGER NOT NULL DEFAULT 0, last_error TEXT NOT NULL DEFAULT '', failed_since INTEGER NOT NULL DEFAULT 0, created INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS webhook_subs_connection ON webhook_subs(connection);
CREATE TABLE IF NOT EXISTS webhook_verified (
 connection TEXT NOT NULL REFERENCES families ON DELETE CASCADE, url TEXT NOT NULL, expires_at INTEGER NOT NULL, PRIMARY KEY(connection,url)
);
-- Companies whose machines must forget the SSH keys of somebody who left.
CREATE TABLE IF NOT EXISTS owners_sync (company TEXT PRIMARY KEY, rev INTEGER NOT NULL);

CREATE TABLE IF NOT EXISTS company_github (
 company TEXT PRIMARY KEY REFERENCES companies, org TEXT NOT NULL, org_id INTEGER NOT NULL,
 installation_id INTEGER NOT NULL, connected_by TEXT NOT NULL REFERENCES accounts,
 connected_at INTEGER NOT NULL, rev INTEGER NOT NULL
);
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
CREATE TABLE IF NOT EXISTS github_states (
 hash TEXT PRIMARY KEY, session TEXT NOT NULL REFERENCES browser_sessions(hash) ON DELETE CASCADE,
 company TEXT NOT NULL REFERENCES companies, rev INTEGER NOT NULL,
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
-- The optional onboarding webhook (events.go). Only opaque invitation IDs leave
-- the server. A waiting event belongs to its destination, not to a new one.
CREATE TABLE IF NOT EXISTS onboarding_events (
 id TEXT PRIMARY KEY, destination TEXT NOT NULL, company TEXT NOT NULL, invitation TEXT NOT NULL,
 kind TEXT NOT NULL, created INTEGER NOT NULL, due INTEGER, attempts INTEGER NOT NULL DEFAULT 0,
 status TEXT NOT NULL DEFAULT 'pending', expires_at INTEGER NOT NULL,
 UNIQUE(destination,invitation,kind)
);
CREATE INDEX IF NOT EXISTS onboarding_events_due ON onboarding_events(destination,due);
CREATE INDEX IF NOT EXISTS onboarding_events_expiry ON onboarding_events(expires_at);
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

-- compat.go: delete with it.
CREATE TABLE IF NOT EXISTS old_mm_assertions (
 hash TEXT PRIMARY KEY, account TEXT NOT NULL REFERENCES accounts, company TEXT NOT NULL REFERENCES companies,
 credential_hash TEXT NOT NULL, expires_at INTEGER NOT NULL
);
