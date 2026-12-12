# Skills over MCP: hub and `mm mcp`

[Extension overview](https://modelcontextprotocol.io/extensions/skills/overview) · [published wire specification](https://github.com/modelcontextprotocol/ext-skills/blob/main/specification/beta/skills.mdx) · [installing the data](../deploy/hubs/README.md#hub-skills-data-volume)

Use JSON-RPC 2.0 on `POST /api/<tenant>/mcp` (hub), on the guarded loopback
`POST /mcp` (mm), or as newline-delimited JSON on mm stdio. Hub calls use the
normal TLS and per-request device authentication, not a PocketBase browser
session. An absent, revoked or foreign hub bearer gets HTTP 401 before method
dispatch. mm uses its private local API credential, enumerates the active
account's enrolled companies, checks each hub's capability with its device
bearer, and never resolves a skill URI as a network address.

## Discovery and lookup

`initialize` and `server/discover` include the following **capabilities fields**:

```json
{"resources":{},"extensions":{"io.modelcontextprotocol/skills":{}}}
```

There is no `directoryRead`, subscription, or dynamic manifest. `resources/list`
with `{}` lists the root markdown resources (`uri`, `name`, `description`,
`mimeType`) under `result.resources`; supporting files are in the manifest.

The published extension specifies `server/discover` for revision `2026-07-28`.
We also expose the same fields and methods to existing initialize-era clients.
This extension does not change the versions negotiated by mm's other methods.
Examples below use initialize-era requests. For stateless requests include
`params._meta` on **each** request, e.g.:

```json
{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientInfo":{"name":"example","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}}
```

Example hub exchange (the file ends in one LF):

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

## mm aggregation

Same requests/results, except **all** URI positions (entry, manifest, lookup,
contents) gain the enrolled company slug as authority and entries get `company`.
Here is `skills/get` through mm; `skills/list` returns that exact entry in `skills`:

```json
{"jsonrpc":"2.0","id":4,"method":"skills/get","params":{"uri":"skill://arca/sample/SKILL.md"}}
{"jsonrpc":"2.0","id":4,"result":{"resultType":"complete","ttlMs":0,"cacheScope":"private","_meta":{"io.modelcontextprotocol/serverInfo":{"name":"mm","version":"1"}},"skill":{"company":"arca","uri":"skill://arca/sample/SKILL.md","frontmatter":{"name":"sample","description":"Test"},"resources":[{"uri":"skill://arca/sample/SKILL.md","size":46,"digest":"sha256:65f920db6a8bafd013ab8171d0005e240c5002752006e3e8dfab4c3a7a6a7217"}]}}}
```

`resources/read {"uri":"skill://arca/sample/SKILL.md"}` routes to ARCA only;
its content URI has the ARCA prefix and its bytes match the hub example. mm
includes the same `_meta` on list/read. Hub stateless results identify the hub
in `_meta`. The extension does not prescribe a company label: the prefix keeps
same-named skills distinct without changing the verified frontmatter. No hub
advertisement means no entries from that hub; an upstream failure is an error,
not evidence the catalog is empty.

## Publication, exclusions and errors

* The configured directory is tenant-private, on a trusted operator-writable volume.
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
