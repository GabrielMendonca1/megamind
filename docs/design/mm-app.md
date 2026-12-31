# mm, the app in the terminal

`mm` alone, in a terminal, opens one full screen with everything in it. Nobody has to know a
subcommand. Where there is no terminal it prints what it printed before. `mm work`, `mm hive`,
`mm quota`, `mm channels` and `mm approve` open the same app at that page; their flags, `--json` and
output outside a terminal stay as they are.

```text
 mm   1 Home  2 Work  3 Hive  4 Quota  5 Accounts  6 Settings                     Omni
```

- `1`–`6` change the page from everywhere but a text field. `tab` changes the company. `?` keys, `esc` back, `q` leave.
  Each page keeps its place while the person is on another one.
- Below 74 columns the row has the numbers and the name of the open page. Works from 40×15, without
  colors, on light and dark ground, and with the wheel.
- One loop draws, reads keys and loads. A page only says what it needs, draws and takes keys. What is slow runs
  aside; a page shows its last answer and how old it is. An error says what happened and the one thing to do.
- Words of others are cleaned as in workview. No login, key or token is ever drawn or logged.

| Page | Shows | Does |
|---|---|---|
| Home | what waits for the person first (approvals, questions of the hive), then who works now, the hive in one line, the account nearest its limit, and only what is wrong with this computer. Every line opens its page | open |
| Work | what `mm work` shows, with the network and approvals | the same |
| Hive | on or off, its computer, when it last looked; setup as a short list with a mark for each step while one is missing; its signals | what `mm hive` does |
| Quota | each AI account: this session and this week as bars, when they reset, which one is in use; of this computer and, for an owner, of the hive's. Then what the company's workers and hive spent today and in 7 days, by model | use another account |
| Accounts | of this computer: Megamind, Claude, ChatGPT, GitHub, WhatsApp, Gmail, connected or not | connect, disconnect, choose the chats a project may read. A login leaves the full screen, runs as today, and comes back |
| Settings | the hive: computer, model, reviewer, how often it looks (15, 30 or 60 minutes); that it does not write to my sessions; keeping the projects here; approving with a fingerprint; version | change |

Nobody turns on what costs money by one key: turning the hive on, or changing its computer or models, shows what
will happen and asks for the fingerprint.

## Words between server and mm

Both sides announce `hive_v2`. Without it the page says that the server is older, and the rest works.

**`POST /hive/state`**, with the credential of the hive's computer, or of an owner's computer that could be it. mm sends it after a
look, after a change of an account, and at most once a minute:

```json
{"accounts": [{"name": "github", "connected": true},
  {"name": "claude", "connected": true, "session": {"used": 12.5, "resets": 1767200000000}, "week": {"used": 40, "resets": 1767700000000}},
  {"name": "chatgpt", "connected": false}, {"name": "whatsapp", "connected": true, "allowed": 2}, {"name": "gmail", "connected": false}],
 "projects": {"on": true, "here": 21, "failed": 1}, "looked_at": "2026-12-31T16:00:00Z"}
```

Never a name of a login, an address, a chat or an error text. 204. The server keeps the newest of each computer.

**`GET /person/work`**: `hive` has also, for an owner, `device` (the id of its computer), `state` (as above, with `at`), `model`, `reviewer`, `look_minutes`, and
`computers`: `[{"id", "label", "here": bool, "state"?}]`, those of this owner that announce `hive_v1`. An owner gets `hive` with
`on` false also when there never was one. Everybody gets `spent`:
`{"today": 1.2, "week": 9.8, "models": [{"model": "…", "week": 4.1, "runs": 12}], "hive_week": 3.0}`, of what they may see.

**`POST /person/hive`** takes also `{"set": {"device", "model", "reviewer", "look_minutes", "on": true}, "signature": "…"}`, owners only.
The signature is that of the key of this computer, as for an approval, of
`megamind hive v1\n<company>\n<device that signs>\n<device>\n<model>\n<reviewer>\n<look_minutes>\n<time>` and the call has `time`,
RFC 3339, at most five minutes old. A signature counts once. `{"look_minutes": 30}` alone needs no signature.
`GET /teams` has `look_minutes` for the hive, 15 when nobody chose.
