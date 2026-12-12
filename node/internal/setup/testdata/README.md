# mm setup — client table and fixtures (§9 V1, owner of the table: megamind-read-capability)

- `spec.json`: paths, format, entry per client and the write rules.
- `<client>.before.*` → `<client>.after.*`: what `mm setup --client <client>` must produce, with mm at `/Users/x/.local/bin/mm`.
  - Claude Code: replaces the legacy `megamind` entry and keeps `canvas` and the other keys.
  - Codex: replaces the `[mcp_servers.megamind]` table and its subtable `.env`, and drops `OMNI_MEGAMIND_TOKEN` from `env_vars`. It keeps the comments, `node_repl` and `profiles.fast` byte for byte.
  - Gemini: creates `mcpServers` when it is missing.
  - Antigravity: an empty file is treated as `{}`.
- `windows.*`: the same entries with the path `C:\Users\x\...\mm.exe`. In TOML a literal string ('…') avoids escaping the `\`. In JSON it is escaped normally.
- Idempotency: running it on `after` produces `after` again, with no backup.
- Validated against the real files on Gabriel's Mac on 2026-12-05 (structure only; no values were copied). The Windows paths assume each client uses its home (`%USERPROFILE%`), as on the Mac.

The JSON fixture outputs are unchanged: they already match a
splice of the managed value or insertion of the missing key. Additional tests
cover compact and irregular whitespace, tabs, CRLF, and a missing final newline.
Codex drops comments between Megamind settings. Comments and blank lines
leading into the next table are preserved, with their original line endings.
The Codex output fixture now retains both separators around the removed `.env`
subtable, so it has one additional blank line before `[profiles.fast]`.
