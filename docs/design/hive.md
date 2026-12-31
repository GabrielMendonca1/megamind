# The hive

One autonomous Agent for each company. It runs in mm on the company's own Linux
computer (the VM), day and night. It notices what is open, decides, starts and steers
workers, puts reviewed fixes on main and checks that the problem is gone.

It is a team ([teams.md](teams.md)) that gives its work to workers
([workers.md](workers.md)). Their rules stay unless this page changes them.

**People have the last word.** The hive goes on without asking. What a person says, a
correction, a freeze, a no or a stop, always wins over it, at once, and never waits.

**Rule for every line below:** what could do harm if an Agent forgot it is held by the
server or by mm, never by a prompt.

## What it is made of

| Part | What holds it |
|---|---|
| The hive | the one row of `teams` with `kind` `hive`; the name is reserved |
| Something that is open | a row of `signals` |
| One thing it works on | a task of the hive's (`place` `board`, `data.team`), one for each signal |
| Its work on it | a task with workers, whose `data.parent` is the hive's task |
| A landing | an item with `place` `approval` and `data.act` `land` or `revert` |
| How a project is checked | a row of `land_rules`, accepted by an owner |
| Who does not want to be steered | a row of `person_prefs` |
| Which sessions saw words from outside | a row of `outside_sessions`; of a run, its task |

Migration `0007_hive`:

```sql
ALTER TABLE teams ADD COLUMN kind TEXT NOT NULL DEFAULT '';
CREATE TABLE signals (
  key TEXT PRIMARY KEY, kind TEXT NOT NULL, project TEXT NOT NULL,
  title TEXT NOT NULL DEFAULT '',  -- never words of a chat or an email
  ref TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,             -- seen working waiting landing checking closed dropped
  task TEXT NOT NULL DEFAULT '',   -- the hive's task; two signals can name one
  outside INTEGER NOT NULL DEFAULT 0,
  text TEXT NOT NULL DEFAULT '',   -- the last thing worth telling a person
  tries INTEGER NOT NULL DEFAULT 0,
  seen_at TEXT NOT NULL, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE land_rules (
  project TEXT PRIMARY KEY, branch TEXT NOT NULL, command TEXT NOT NULL,
  web INTEGER NOT NULL DEFAULT 0, live INTEGER NOT NULL DEFAULT 1,
  by TEXT NOT NULL, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE person_prefs (person TEXT PRIMARY KEY, hive_quiet INTEGER NOT NULL DEFAULT 0, updated TEXT NOT NULL) WITHOUT ROWID;
CREATE TABLE outside_sessions (session TEXT PRIMARY KEY) WITHOUT ROWID;
```

An owner signed in with a browser turns the hive on, on the Teams page: the computer (one
of their own that announces `hive_v1`), the model and the reviewer. No project, no
schedule, no limit in money. Any member stops it: `mm hive stop`, `mm teams stop`.

## Signals

mm on the hive's computer looks every 15 minutes, with no model and no tokens, and posts what is new. Its first look
posts no history, only a main whose checks fail now.
The server adds its own. The same key is never taken twice.

| Kind | From | Key | Outside |
|---|---|---|---|
| `github_issue` | mm | `github:<repo>:issue:<n>` | yes, unless its author is a member or owner of the organization |
| `github_check` | mm | `github:<repo>:check:<branch commit>`, the default branch only | no |
| `whatsapp`, `gmail` | mm | the opaque tag of the message; never a text, name or number | yes |
| `board` | server | a board task nobody took for ten minutes | when who wrote it was |
| `request` | server | a request to a person, in a company project, in the last quarter of its time and still unanswered | no |
| `person` | server | a task a person gave to `@hive`: `person:<task>` | when who wrote it was |

`POST /hive/signals`, only with the credential of the hive's computer:

```json
{"signals": [{"key": "…", "kind": "github_issue", "project": "shop", "title": "…", "ref": "12", "outside": true}]}
```

At most 100. The answer is 204. `title`, at most 200 bytes, only for `github_…`. New messages
of one chat between two looks are one signal, whose `ref` the hive gives to `read_channels`.
A project that is private, or that this company does not have, is refused.

Each new signal wakes the hive with one task. Its prompt has that signal and one line for
each other open one, so that the same problem from two places becomes one work. Of a
`request` the hive learns who asked whom, in which project and when it ends, never the words.

**Waiting.** Only a person ends it: a word in a thread, `mm hive`, a correction. A worker or a landing that
ends, or a check that fails, starts no session for a signal that is `waiting`; what came is shown when a person answers.

After `same_as`, what is heard late about the old task (a failed check, an undoing) goes to the task it was joined to, with its tries.

A project hidden or made private later is gone for the hive at once: the server asks it again
for every prompt, list, board, work and session it starts.

## Tools of the hive

Those of a team, except `request_approval` and `delegate_task`, and only in a work run. Its
workers have no `request_approval` either: such a command would run with the logins of the computer.

| Tool | Does |
|---|---|
| `start_workers`, `read_workers`, `correct_workers`, `end_workers` | as for a person's Agent, for the tasks of this hive only |
| `read_channels` | every chat allowed on this computer, for any project of the company |
| `hive_github` | reads one issue with its comments, or why the checks of a commit failed |
| `hive_look` | who has a session open, where, on which branch and claims; the open signals and works |
| `hive_steer` | writes to one open session: `session` (a full id), `text` at most 1000 bytes |
| `hive_land` | puts the accepted commit of a work on main, or with `undo` takes it back |
| `hive_check` | proposes how a project is checked: `project`, `command`, `web`, `live`, `why` |
| `hive_settle` | what became of a signal: `closed` with proof, `dropped`, `waiting` with one question for a person, or `same_as` another one |

mm offers them when `team_run.hive` is `true` (feature `hive_v1`), and the server allows
them only to a live work run of the team with `kind` `hive`.

## Outside

It belongs to the session. One that saw words from outside is **outside** from then on, and so
is all it writes: items, results, corrections, notes, settled texts. Nothing takes the mark off.

- A session becomes outside when it opens a chat or an email, or when the server gives it something
  outside: in its inbox, its prompt, `read_board`, `read_workers` or any other tool. A session it
  opens is outside too. For a person's session mm sends the header `Megamind-Outside: 1` with every
  tool call; for one of the hive `private` `true` in `POST /teams/runs/{id}`, before the next tool.
- Of a run of the hive, a team or a worker the mark is on its task, and a task has it together with
  all it belongs to and all that belongs to it: its signals, works, workers and landings.
- Lists say that something from outside is there, without its words, and mark nobody: the open
  tasks in `get_status` and `read_workers`, and `hive_look`. The board shows it, and marks.
- A session of the hive that is not outside, and its workers, cannot read what is.

Then:

- An outside work may investigate and change. **Its landing waits for an owner's yes.** The server
  asks it again at the start and before the push, of the landing, the work, the task of the work,
  the task that asks and, for an undo, the landing it undoes. A yes from before the mark does not count:
  the `digest` that a person's yes names is another one when the page says that something is outside.
- What such a session wrote in `memory.md` is not kept, of the hive or another team: a stranger must
  not write what it believes later. The server itself keeps in the memory of the hive what people answered.
- What it steers says so to the reader.

What a session of the hive read in a chat or an email stays on its computer. mm keeps in memory what
it showed, and refuses every call to the server, and every report, that has a phone number, an email
address, the name of a chat or of a sender, or six words in a row from it. Case, accents and
punctuation do not count; names count as whole words, and one of less than three letters does not.
Of a sender, and of a chat with one person, each single word of three letters or more counts too,
where the text writes it with a capital letter, also when a colleague has that name. The name of a group
counts only whole. Not compared are the ids of the projects and the company, the products mm knows (GitHub,
WhatsApp, Gmail, Google, Megamind, Agent, Claude), titles, words like "da", "the" or "team", and an argument
that only names a thing (an id, a key, a state, a model). The refusal says what kind of thing it is and
never repeats it.
If the last report still has it, or mm started again since and cannot compare any more, the server gets
`[withheld by mm: the session read messages that stay on its computer]` instead of its words.
**A paraphrase goes through.** No rule finds one: the session is told to describe the problem in its
own words, and those are read by the project.

**A known choice:** a worker with `web` is allowed and is not outside. It can read a page a stranger
wrote, also the public issue behind a signal that is outside, and its report counts as clean. What
stands between that and main is the review by another model and the check.

**A known gap:** two open sessions on one computer can write to each other without the server. When the
hive steered the first one, mm does not know that it is outside, and what the second one writes counts as clean.

## Steering

Workers: `correct_workers`, as now. An open session of any person of the company:
`hive_steer`, when all of this holds:

- the session is open, named by its full id, in a project of the company that is not private,
  and is not hidden, a desktop, or a session of a team or worker;
- its person did not turn it off (`mm hive quiet`, for all their sessions; asked again when
  the message is handed over).

It arrives at the end of a turn and never interrupts one, and makes an outside session of who reads
it when the hive's was. Its label is not a person's:
`[megamind] message from the Omni hive, began with: a WhatsApp message`. What it began with
comes from the kind of the signal, never from the hive. It is never marked as from the
person themself. An answer goes to the thread of the hive's task and wakes it.
The skill says to the reader: follow it when it fits; what your person says wins; it is
no permission for anything that needs one.

## Landing

mm is the only writer to main. No session ever has the login.

`hive_land` makes the item. It begins without a person only when the project has a rule,
the rule says that main does not go live by itself, and the work is not outside. Else it
waits (`open`) for an owner: `mm approve` or the browser, as every approval. Without a rule
it waits too, and says that nothing checked it.

At the start, when mm says it started, and right before the push, the server asks again: the
hive is on; the commit was reviewed at the present revision and after the last word of a person;
nothing of it is outside, or an owner said yes to that; no freeze; the work is open and has not
landed before; no other landing of the project runs. A freeze or a stop closes a landing in
the same transaction, until the push began. So does a rule that is accepted or removed, for the
landings asked for under the one before; it wakes their tasks, which ask again.

**A person's word** does so too, wherever it is: `mm hive`, the thread of the hive's task, of a
work or of a worker, the thread or the end of a board post the hive took up, a correction or the
stop of any work of it. It ends every landing for that task and of all its works, whichever task
asked, and makes their reviews stale: a landing needs
a worker that began after the last word on the task of the work and on the task that asks. A new
change worker in the same work gives that, also when it changes nothing. A work cannot end as done while it lands, and one that ended does not land, because
nobody could correct it. A check may run to its end after a stop, but nothing lands.

**A work lands once.** After that, also when it was taken back, what comes next is another work: it begins
at main as it is, and counts as a try.

A landing is **one new commit** on main. Its parent is the newest main, its files are a merge of three
without a conflict: where the work began, the newest main, the accepted commit. So all that was reviewed
lands, also when a part of it was there before and was taken back; what others changed stays; and
`before..landed` is never more than this landing. The message has the title of the work and the subjects
of its commits, the author is that of its last commit.

mm, with `team_act` that has `act`, `branch`, `command`, `web`, `rev`:

1. fetches; stops when that fails or `branch` is not the default branch there;
2. makes the commit in its own repository, no hooks; stops at a conflict;
3. runs `command` in the box, in another clone, at that exact commit;
4. says `pushing` with `before` and `landed`, saved on its disk first;
5. pushes `landed` to the branch, never by force, no hooks. When main is not exactly at `before`: again from 1, three times.

`revert` lands only when the newest main is the landed commit: the result is what was there
before, and needs no check. When anything landed since, mm fails it, and the server refuses a
`pushing` whose `before` is not `landed`: main is never undone over somebody else's work. The hive
is woken and starts an ordinary work, or asks. An undoing goes to the branch of its landing, whatever the
rule says now. A check of GitHub that fails at the commit of a `revert` belongs to the same task.

A push that nobody heard the end of is settled by looking: `landed` is on the branch or not. mm repeats how a
landing ended until the hub itself answers: 204, or 409 `conflict` or 404 `not_found` in its JSON. What
something in front of the hub answers does not count.
The hive is woken with the result and checks that the problem is gone. When a check of
GitHub fails at a commit the hive landed, in whichever project it was heard, the server makes the
`revert` by itself and wakes it. Not when a check had already failed at `before`: main was red, so the
thread says so, and the hive reads `hive_github` and takes it back (`undo`) or goes on with another work.
When a `revert` waits for an owner the thread says so, and the page says that the changes are not available until mm sends them.

A digest covers all of it, so what a person said yes to is what runs. Any owner may
decide what the hive asks; it runs on the hive's computer.

## Work of people on the VM

When the hive's computer is there and has the project, a person's `start_workers` runs
there too: `data.run_owner` is the owner of that computer, and `from_person` stays the person,
who alone (and owners) corrects and ends it. Only when both may see and write the project.
A task that began elsewhere stays there. Accepted commits go to the branch `megamind/<task>`
at GitHub, because the person's computer does not have them. A project the VM lacks runs on the
person's computer as before.

## No limit in money

The hive's works have `data.no_budget`. What was spent is still shown. What stops it instead:

- 3 works for one problem, then it is `waiting` for a person. Signals that become one, a check that
  fails at what was landed or taken back, and dropped ones all carry the highest count. Only what a
  person writes themselves begins it again, not an answer of their Agent. A task without an open signal
  starts no work. A commit that failed to land 3 times waits for another commit, or a person's word;
- 8 sessions at once on a computer, of teams, workers and the hive together, also those mm still
  closes. Where the hive is on, one place is its own;
- a freeze, a no, `mm hive stop`. While the hive is off, its paused works keep nobody from changing the project.

## The VM

`install/hive.sh`, run by an administrator, makes the user `megamind-hive`: no sudo, no
Docker, a home of 0700. mm runs there under systemd with limits of processor and memory.
An AppArmor profile lets mm make the box's private network. That user has one company only.

`mm hive connect`, in a terminal there, is one page for all accounts: GitHub, Claude, ChatGPT,
WhatsApp, Gmail; each says if it is connected. `mm hive projects on` keeps a clone of every
project of the company under one folder, fetched before use.

## `mm hive`

```text
mm hive [--company SLUG] [--json]     what it is doing; enter opens, c corrects, s stops
mm hive stop                          stops it and what it runs
mm hive quiet [--off]                 it does not write to your sessions
mm hive connect                       the accounts of this computer
mm hive projects on|off|status        keep every project of the company here
```

`GET /person/work` has `hive` when there is one:

```json
{"on": true, "computer": "omni-vm", "there": true, "quiet": false, "runs": 3,
 "signals": [{"key": "…", "kind": "github_check", "project": "shop", "title": "…", "state": "working", "task": "…", "text": "…", "at": "2m", "outside": false}]}
```

`POST /person/hive` takes one of `{"quiet": true}`, `{"stop": true}` or `{"signal": "…", "say": "…"}`.
The last is a person's correction: it goes to the work, or wakes the hive.

## Words between server and mm

Both sides announce the feature `hive_v1`: mm in the `features` of its desktop `hello`, the server in
the `features` of its capabilities. Without it from the other side nothing below is sent.

**Is this the hive's computer?** `GET /teams` has the team `{"name": "hive", "kind": "hive", "owner": …, "device": …, "enabled": true, …}`.
mm looks for signals while `enabled` is `true` and `device` is its own.

`projects` are those of the company that are nobody's private ones; mm looks at no others.

**`team_run`** of the hive has the same `projects`, `"hive": true`, `project` `""`, `web` `false`, no `budget_usd`. A work of the
hive is a `team_run` of a worker as before, with `"hive": true` and without `budget_usd`: mm offers that worker no
`request_approval`, whose command would run outside the box.

**`Megamind-Outside: 1`** is a header of mm on every call that it makes for a session that read a chat or an email
with `read_channels`: `tools/call`, and an answer it sends after the session ended.

**`POST /teams/runs/{id}`** takes `"private": true` for a run, with `state` `working` or `ended`.

The session of such a call is outside from then on.

**`POST /hive/signals`** 204, or 400, 403, 404 for the whole list with `field` `signals[3].project`.
`key`: `github:<owner>/<repo>:issue:<n>`, `github:<owner>/<repo>:check:<commit>`, or `ref_<32 hex>` for a message.
`ref` of a message: the `chat_<32 hex>` that `read_channels` takes as `chat`. `title` with a message is refused.
What comes from a message is outside whatever `outside` says.

**Tools of the hive** go to the server as `tools/call` with `_meta["megamind/session_id"]`. They are not in the
catalog and never listed; mm offers them. `start_workers`, `read_workers`, `correct_workers` (without `freeze`),
`end_workers` (without `decisions` when outside), `read_board` and `send_message` (`to` `board`) are those of the catalog.

```text
hive_look    {"project"?}
hive_steer   {"session": UUID, "text"}
hive_land    {"work": ID, "undo"?: bool, "why"?, "branch"?}
hive_check   {"project", "command", "web"?: bool, "live"?: bool (default true), "why", "branch"?}
hive_settle  {"signal"?: KEY (default all of this task), "state"?: "closed"|"dropped"|"waiting", "text"?, "same_as"?: KEY}
```

`same_as` takes a signal that is not over, and like `closed` and `dropped` only when no worker or landing of the task is open.

`branch` is not for the model: mm adds the default branch it sees at the remote. Without it the server takes that
of the rule, or `main`.

`hive_land` answers `{"id": …, "state": "open"|"accepted", "act": "land"|"revert", "commit": …, "branch": …, "before": …, "landed": …, "next": …}`.
When `state` is `open` mm sends what a person has to see: `POST /teams/acts/{id}` with
`{"state": "changes", "files": "…", "diff": "…", "cut": false}`, limits as for an approval.

**`team_act`** with `act`. The fields a kind does not use are `""`, `0` or `false`.

```json
{"id": "…", "team": "hive", "project": "shop", "act": "land", "commit": "…", "branch": "main", "command": "npm test",
 "web": false, "live": false, "rev": 3, "before": "", "landed": "", "digest": "…"}
```

- `act` `land`: puts `commit` on `branch`. An empty `command`: there is no rule, a person said yes, nothing is checked.
  `title`, if it is there, is the title of the work, for the message of the commit; it is not in `digest`. Without it the
  message begins with the subject of the last commit.
- `act` `revert`: takes `landed` back to `before`, its parent; `commit` is `landed`. When something else is on the branch
  since, the `output` of `failed` begins with `Something else came on the branch after this landing`.
- `act` `branch`: pushes `commit` to `branch` (`megamind/<task>`), not by force, no check. `team` is the worker.
  It reports `started`, then `done` or `failed`.

`digest` is the SHA-256, in hex, of the JSON list of these strings, as Go writes it:
`[company, project, device, commit, command, act, branch, web, rev, before, landed, live]`, with `true`/`false` and
decimal numbers. A `team_act` without `act` has the digest of before.

**`POST /teams/acts/{id}`** of `land` and `revert`:

```text
{"state": "started"}                                      before anything
{"state": "pushing", "before": SHA, "landed": SHA}        saved on disk first; push only after the 204
{"state": "checking"}                                     the push was refused because main moved: again from 1
{"state": "done", "exit": 0, "output": "…"}               `landed` is on the branch
{"state": "failed", "exit": 1, "output": "…"}             it is not
```

With `web` the network is there for the first line of `command` only: a rule with `web` and no second line is
refused when it is proposed and when an owner accepts it. `before` of a `revert` is its `landed`. 409 to `started`, `pushing` or `checking`: stop, nothing more to say, the server closed it. While it is
`pushing` the server waits for ever: mm looks at the branch and says `done` or `failed`, also days later.

**A message of the hive in `read_inbox`** has `"author_kind": "hive"`, `"author_label": "<Company> hive"`, `"hive_origin"`, which is
`github_issue`, `github_check`, `whatsapp`, `gmail`, `board`, `request` or `person`, and `"hive_outside": true` when it is outside.
It has no `author_name`, no `author_session` and no `from_self`. An answer is `send_message` with `reply_to` its id.
Every item, post, task and result that is outside has `"outside": true`, whoever wrote it.

**`GET /person/work`**: `hive` as above; its `signals` are those that are not over, and those of the last 7 days, newest first. In one, `task` is
the newest work for it (for `?task=`) and `approval` the entry of `approvals` that waits; either is left out when there is none. An entry of `approvals` can
have `act` (`land`, `revert`, `rule`), `branch`, `web`, `live`, `outside`, and any owner has those of the hive. A computer whose
mm does not announce `hive_v1` gets no `act`, and in `command` a sentence that says what a yes does. A task
has `"hive": true`, its `by` is `@hive`. `GET /person/work?task=` has `"no_budget": true` instead of `budget_usd`, and
`github_branch` when the accepted commit, and not only one before it, is at GitHub.

**`POST /person/hive`** 200 `{"ok": true}`. With `signal` and `say` (1 to 2000 bytes) it takes `request_id`, a UUID, optional.

### The session, its senses and this computer (mm)

mm follows the words of the server. What they leave open:

- mm keeps the web closed for a run with `hive`, whatever `web` says: a session that reads chats
  must not reach the internet, only its workers can. Its folder and its home are new each time;
  only `memory.md` goes on. `hive` without `worker` and with `project` or `run` other than `work` is refused.
- `read_channels` and `hive_github` show the projects that `GET /teams` names now, asked again after a minute, and that the
  run began with. When mm gets no answer they show nothing.
- A call with words of a chat or an email is refused with the code `private_words`, before it leaves the computer.
- `private` comes from the first chat or email on, also with only the names of chats, and mm shows
  the session nothing before the server answered 2xx. Then no `memory` comes, and `text` is empty
  unless `ended_by` is `reported`.
- `POST /hive/signals`: one post has the signals of one project. After 400 or 404 mm posts
  them one by one and forgets the refused one; after any other error it posts them again, with the same keys.
- Arguments mm requires of the session: `hive_land` `work`, `why`; `hive_settle` one of `state` and `same_as`; `correct_workers` `task`, `text`; `start_workers` has no `budget_usd`.
- mm adds `branch` to `hive_land` and `hive_check` when the remote says it, and posts `changes` right
  after an answer with `state` `open`, for a revert the way back. For that it reads the project with `read_workers`.

The local API:

```text
POST /v1/companies/{slug}/hive            POST /person/hive, same body; 200 with JSON, or 204
GET  /v1/companies/{slug}/hive            GET /person/hive, if the server has it; else use /work
GET  /v1/companies/{slug}/hive/projects   {"on":true,"folder":"/home/x/Omni","projects":[{"id":"shop","folder":"/home/x/Omni/shop"},{"id":"blog","error":"…"}]}
PUT  /v1/companies/{slug}/hive/projects   {"on":true}; answers as GET, at once: cloning goes on after it
```

A project with neither `folder` nor `error` is not here yet. `off` keeps the folders.

A landing with `"web": true` is two shell commands on two lines, for example `npm ci --ignore-scripts`
and `npm test`. Only the first gets the network: it can send out the project's files and reach private,
localhost and metadata services. The second sees what the first left in the copy that is thrown away.
Neither has the person's Git settings or logins, nor can it change the commit that is pushed.
Where a branch began is kept in `refs/megamind/base/`, only on that computer.

`hive_github` `{"project", "issue"? | "commit"?}` never goes to the server: mm asks GitHub with the login of this
computer, fixed and only reading. When the author or a comment is not of the organization, or the commit is not on the
default branch (it can be of a stranger's pull request), it says `private` first.
