# Skills over MCP

[Extension overview](https://modelcontextprotocol.io/extensions/skills/overview) · [published wire specification](https://github.com/modelcontextprotocol/ext-skills/blob/main/specification/beta/skills.mdx) · [installing the data](../deploy/hubs/README.md#hub-skills-data-volume)

Three places serve them, with one implementation (`server/internal/megamind/skills.go`):

| Where | Who | Addresses |
|---|---|---|
| `POST /api/<company>/mcp` | a device or connector of that company | `skill://<skill>/<file>` |
| the server's MCP address (`/mcp`) | a personal agent | `skill://<company>/<skill>/<file>`, every company it reaches |
| `mm` (`POST /mcp` on the loopback, or stdio) | a session on a computer | the same, for the companies this computer is registered in; mm asks the server (`POST /api/me/skills`) |

An absent, revoked or foreign bearer gets HTTP 401 before method dispatch. The
membership is checked on every read. A company the person is not in, one that
does not exist and a skill that does not exist answer the same. A skill address
is never resolved on the network.

## Discovery and lookup

`initialize` and `server/discover` include the following **capabilities fields**:

```json
{"resources":{},"extensions":{"io.modelcontextprotocol/skills":{}}}
```

There is no `directoryRead`, subscription, or dynamic manifest. `resources/list`
with `{}` lists the root markdown resources (`uri`, `name`, `description`,
`mimeType`) under `result.resources`; supporting files are in the manifest.

A personal agent that does not know the extension has the tool `skills`: without
arguments it lists them, with `uri` it reads one file, in pieces (`offset`). A
client that declares the extension (2026-07-28) is not offered the tool.

The published extension specifies `server/discover` for revision `2026-07-28`.
We also expose the same fields and methods to existing initialize-era clients.
This extension does not change the versions negotiated by mm's other methods.
Examples below use initialize-era requests. For stateless requests include
`params._meta` on **each** request, e.g.:

```json
{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"example","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}
```

Example exchange at one company (the file ends in one LF):

```json
{"jsonrpc":"2.0","id":1,"method":"skills/list","params":{}}
{"jsonrpc":"2.0","id":1,"result":{"resultType":"complete","ttlMs":0,"cacheScope":"private","skills":[{"uri":"skill://sample/SKILL.md","frontmatter":{"name":"sample","description":"Test"},"resources":[{"uri":"skill://sample/SKILL.md","size":46,"digest":"sha256:65f920db6a8bafd013ab8171d0005e240c5002752006e3e8dfab4c3a7a6a7217"}]}]}}
{"jsonrpc":"2.0","id":2,"method":"skills/get","params":{"uri":"skill://sample/SKILL.md"}}
{"jsonrpc":"2.0","id":2,"result":{"resultType":"complete","ttlMs":0,"cacheScope":"private","skill":{"uri":"skill://sample/SKILL.md","frontmatter":{"name":"sample","description":"Test"},"resources":[{"uri":"skill://sample/SKILL.md","size":46,"digest":"sha256:65f920db6a8bafd013ab8171d0005e240c5002752006e3e8dfab4c3a7a6a7217"}]}}}
{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"skill://sample/SKILL.md"}}
{"jsonrpc":"2.0","id":3,"result":{"resultType":"complete","ttlMs":0,"cacheScope":"private","contents":[{"uri":"skill://sample/SKILL.md","mimeType":"text/markdown","text":"---\nname: sample\ndescription: Test\n---\nHello!\n"}]}}
```

Direct lookup needs no earlier list. `name` and `description` live **inside**
`frontmatter`, alongside any other YAML fields, not in a replacement summary.
Sizes count raw bytes, not characters. `blob` is base64 for non-UTF-8 or NUL-
containing files; verify decoded bytes. MIME type may be absent for unknown types.
Lists are a single complete page (no `nextCursor`; do not supply a cursor).

## Several companies

Same requests and results, except **all** URI positions (entry, manifest, lookup,
contents) gain the company slug as authority and entries get `company`. Here is
`skills/get` through mm or a personal agent; `skills/list` returns that exact
entry in `skills`:

```json
{"jsonrpc":"2.0","id":4,"method":"skills/get","params":{"uri":"skill://arca/sample/SKILL.md"}}
{"jsonrpc":"2.0","id":4,"result":{"resultType":"complete","ttlMs":0,"cacheScope":"private","skill":{"company":"arca","uri":"skill://arca/sample/SKILL.md","frontmatter":{"name":"sample","description":"Test"},"resources":[{"uri":"skill://arca/sample/SKILL.md","size":46,"digest":"sha256:65f920db6a8bafd013ab8171d0005e240c5002752006e3e8dfab4c3a7a6a7217"}]}}}
```

The bytes, sizes and digests match the company's own. `_meta` names who answered
(`mm`, or the server on the 2026-07-28 protocol). The extension does not prescribe
a company label: the prefix keeps same-named skills distinct without changing the
verified frontmatter. A company that cannot be read is an error, not evidence
that the catalog is empty.

## Publication, exclusions and errors

* An owner publishes from their computer, without entering the server:

  ```sh
  mm skills                                   # what the companies have
  mm skills publish ./acme-ops [--company acme]   # publish, or replace whole
  mm skills remove acme-ops [--company acme]
  ```

  The folder's name is the skill's. Hidden files and what `.skillignore` lists stay on
  the computer. The server (`PUT` and `DELETE /api/me/skills/<company>/<skill>`, the
  owner's mm only, never a personal agent) refuses a skill it would not serve whole, and
  then the old one stays. Up to 5 MiB. The server logs who published what.
* The directories are the company's own: `<COMPANY>_SKILLS_DIR`, if the operator set one (such as a
  checkout of the company's repository), and `skills/` in its data, where `mm` publishes. The first has
  priority, and its skills change only there. There is no setting for all companies: it would show the
  notes of one to another. Both are on trusted operator-writable volumes.
  Each direct child is one skill. Nested files are supporting files. Files are
  enumerated at request time: publishing a change needs neither restart nor build.
  Empty/missing catalog → `skills: []`. An invalid skill is not listed. Limits:
  512 files and 16 MiB total per skill; 1 MiB per file to bound encoded transport sizes.
* Never put login material there. Optional `.skillignore` is **not** gitignore:
  one literal slash-separated relative file or directory path per line; whitespace,
  blank lines and `#` comments are ignored. No globbing or negation. Neither it
  nor excluded files can be read. Additionally, below `references/`, basenames
  containing `login`, `credential`, `secret` or `password` (case-insensitive) are
  omitted. Links and nonregular files are not published.
* Read only the exact canonical URI returned; hidden files, aliases, unknown
  skills/files, traversal and unenrolled company URIs get JSON-RPC `-32602`.
  I/O or upstream failure: `-32603`. Errors never include filesystem paths.
* Only fetch on activation or on-demand use. Host approvals bind to originating
  server, skill URI and whole manifest, not to `name` alone. Verify byte length,
  digest and root frontmatter before use. Refresh with `skills/get` and reapprove
  changed manifests; a successful read is not permission to execute code.
