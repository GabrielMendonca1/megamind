These fixtures were generated with Node's `JSON.stringify` using the same
expressions as the App writer (`company-files.ts`):

```js
JSON.stringify({ slug, name, account, mcp_url, events_url, token_file })
JSON.stringify({ account }) / ({ signed_out: true }) / ({ personal: true })
```

`name` deliberately contains quotes, HTML characters, U+2028/U+2029, C0
controls, DEL, a backslash and an astral emoji, where Go's encoding/json
differs from JSON.stringify. The Agent reader is `extensions/megamind/profile.ts`
(`appCompanies`), ported in `agentfiles_test.go`.
