-- Raw tables of a company (not PocketBase collections).
CREATE TABLE IF NOT EXISTS events (seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, kind TEXT NOT NULL,
  item TEXT NOT NULL DEFAULT '', session TEXT NOT NULL DEFAULT '', place TEXT NOT NULL DEFAULT '',
  audience TEXT NOT NULL DEFAULT '', data TEXT NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS mm_device_prefs (
   device TEXT PRIMARY KEY REFERENCES mm_devices(id) ON DELETE CASCADE,
   auto_open TEXT NOT NULL CHECK(auto_open IN ('projects','all','off')),
   home_set INTEGER NOT NULL CHECK(home_set IN (0,1)),
   os TEXT NOT NULL CHECK(os IN ('darwin','win32','linux')),
   updated TEXT NOT NULL
  ) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS mm_operator_upload_chunks (upload TEXT NOT NULL, offset INTEGER NOT NULL, data BLOB NOT NULL, PRIMARY KEY(upload,offset)) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS mm_operator_uploads (id TEXT PRIMARY KEY, actor TEXT NOT NULL, client TEXT NOT NULL, name TEXT NOT NULL, mime TEXT NOT NULL, size INTEGER NOT NULL, sha256 TEXT NOT NULL, received INTEGER NOT NULL, complete INTEGER NOT NULL, expires_at TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS mm_ops_activity(event_id TEXT PRIMARY KEY,user TEXT NOT NULL,vm TEXT NOT NULL,
     preview TEXT NOT NULL, hmac TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS mm_ops_exec_audit (
 event_id TEXT PRIMARY KEY, execution_id TEXT NOT NULL, company TEXT NOT NULL, phase TEXT NOT NULL,
 user TEXT NOT NULL, vm TEXT NOT NULL, command TEXT NOT NULL, started TEXT NOT NULL, ended TEXT NOT NULL,
 exit_code INTEGER, UNIQUE(execution_id,phase));
CREATE TABLE IF NOT EXISTS mm_ops_manual(id INTEGER PRIMARY KEY CHECK(id=1), manual TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS mm_project_repos(project TEXT NOT NULL REFERENCES mm_projects(key) ON DELETE CASCADE,
     github_repo_id INTEGER UNIQUE, repo_url TEXT NOT NULL, present INTEGER NOT NULL DEFAULT 1,
     PRIMARY KEY(project,repo_url));
CREATE TABLE IF NOT EXISTS receipts (item TEXT NOT NULL, person TEXT NOT NULL, session TEXT NOT NULL DEFAULT '',
  delivered_at TEXT NOT NULL DEFAULT '', read_at TEXT NOT NULL DEFAULT '', lease_until TEXT NOT NULL DEFAULT '',
  generation INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (item, person)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_events_at ON events (at);
CREATE INDEX IF NOT EXISTS idx_mm_operator_uploads_actor ON mm_operator_uploads(actor, expires_at);
CREATE INDEX IF NOT EXISTS idx_mm_operator_uploads_expiry ON mm_operator_uploads(expires_at);
CREATE INDEX IF NOT EXISTS idx_receipts_session ON receipts (session, read_at);
CREATE INDEX IF NOT EXISTS idx_receipts_unread ON receipts (person, read_at);
CREATE INDEX IF NOT EXISTS mm_ops_activity_created ON mm_ops_activity(created,event_id);
CREATE TRIGGER IF NOT EXISTS mm_ops_exec_no_delete BEFORE DELETE ON mm_ops_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;
CREATE TRIGGER IF NOT EXISTS mm_ops_exec_no_update BEFORE UPDATE ON mm_ops_exec_audit BEGIN SELECT RAISE(ABORT,'append only'); END;
CREATE INDEX IF NOT EXISTS mm_project_repos_url ON mm_project_repos(repo_url);
-- Singleton rows.
INSERT OR IGNORE INTO mm_ops_manual VALUES(1,'');
