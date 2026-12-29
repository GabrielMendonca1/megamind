# Workers

A person tells their Agent what they want. The Agent, in that same conversation,
splits the work and starts **workers**: temporary sessions, each with one
assignment. There is no new agent to create, no permanent specialist and no
service that thinks. The Agent decides; Megamind keeps the task and holds the
limits. When the work ends the workers are gone, and the project keeps the
decisions.

**Rule for every line below:** if an Agent that forgets it only wastes effort, it
is an instruction to the Agent. If forgetting it could do harm, lose work or
mislead a person, Megamind holds it.

## What it is made of

| Part | What holds it |
|---|---|
| The task: goal, owner, limits, revision | an ask with `place` `board`, `data.workers` `true`, taken by the person from the start |
| One worker: its assignment, model, reviewer | an ask with `place` `board`, `data.parent` the task, `data.team` `w-<its id>` |
| One session of a worker | a *run*, exactly as a team's ([teams.md](teams.md)) |
| A correction, or what a worker found | a note in the thread of the task with `data.seq` |
| A freeze of a project | a note with `data.note` `freeze` or `unfreeze` |

No table and no migration. `teamFind("w-…")` makes a `team` value from the worker's
item, so sandbox, copy, review, approval, cost and restart are the code of teams.

## Tools of the Agent

| Tool | Does |
|---|---|
| `start_workers` | Starts a task with its first workers, or with `task` adds workers to one, raises its limits or resumes it |
| `read_workers` | One task as it is now, or the open ones |
| `correct_workers` | Changes what the task asks for, or with `freeze` holds every protected action of a project and lifts that |
| `end_workers` | Finishes the task (`done`, `failed`) or stops everything (`cancelled`) |

A worker has none of them: a worker never starts workers. Starting, correcting and
ending need the same permission as opening, steering and closing a session.

## Limits, held by the server

- At most `max_parallel` runs of a task at once (3, at most 8), and 8 of one person.
- One `change` worker at a time in a project, over all tasks. It holds the project
  from its first run until it ends, also while its task is paused, while mm closes it
  and while an approved action of it runs. Ending the task gives the project free. `read` workers run beside it; no commit of
  theirs leaves their copy.
- A `change` worker begins at the last accepted commit of its task, and needs a
  reviewer of another model.
- `budget_usd` for the whole task. A run gets a share that no other live run
  has, and one share stays free for a worker added later. What a stopped session did
  not say it cost counts as spent. The budget is never less than what runs already have.
- A run needs a computer of the person that announces `workers_v1`, which means a box.
- The task stays on the computer where its work is. From another one the person reads,
  corrects and ends it.
- Who loses the project, or the right to write, loses the runs with it, at the next
  word of mm and before any approved action.

## Corrections

Everything all workers must know has a number, `seq`, in the thread of the task. A
correction also becomes the task's revision, `rev`. What a worker finds has a number
and no revision: others hear it, and nobody has to start again.

1. mm says every few seconds, with the cost, the highest number its session has
   **received** (`seen`). The answer has what is newer.
2. mm gives that to the session as a steer and counts it as received when the
   session took it. Each run counts for itself, also two of one person.
3. Handed over is not read: a steer can still wait in the queue of a session that is
   writing its report. So mm asks the server before it takes a report, and refuses the
   first report after each correction with the text of the correction in the refusal.
   The model has then read it. If the work already follows it, the report is sent again.
4. The end of a run says as `seen` only what was read that way or was in the prompt.
   The server checks once more: a run that ends with `seen` below `rev` is not used,
   and another run goes on from there.
5. A correction closes every approval of the task that has not begun.
6. A worker that had finished earlier stays finished, at its older revision. The task
   cannot end as `done` until a worker has finished at the present one, and that worker
   made the accepted commit or began at it.

A worker can also write to one other worker: `send_message` with `to`, the id of a worker of
the same task. Only that one hears it, in its session or in its first prompt; the person
and their Agent can read all of it. It is information and never a revision. At most 20
entries for all and 40 direct ones per worker. Who ended or is being reviewed cannot be
written to; the refusal names who can ([live-network.md](live-network.md)).

Received is not applied. The reviewer gets every correction in its prompt and must
refuse work that does not follow them.

A second review is narrower than the first. It gets what the last one refused and the
commit that was refused, and checks that this is right now and what changed since. Only
that, a correction not followed, or a wrong result, lost data or an open door is a reason
to refuse again. The rest it names, and accepts.

## Protected actions

As for teams: the worker asks with `request_approval`, a person approves with `mm approve` or in the browser,
mm runs it once. A correction or a freeze **closes** the open approvals in the same
transaction, so nothing that comes later, such as an unfreeze, can bring one back. mm
asks again right before it runs, and a closed one is refused. A worker that has not read
a correction is shown it instead of asking. While a project is frozen nothing in it can
be approved; who froze it or an owner of the company lifts that. A commit of a worker
needs its review first. Who started the task decides: the command runs on their computer
with their logins.

Accepted commits stay under `refs/megamind/team/` in the project's repository, so that
deleting a branch takes no work away from later workers.

## The conversation

`start_workers` answers at once. The session that started the task is told when the last
worker ends, when one fails and when a person must decide. Any later session of the
person finds the task with `read_workers`.

**If that session is closed**, the work that was given goes on. When its last worker has
ended and nobody came back for two minutes, Megamind asks the task's computer to open a
session of the person's Agent, which takes the next step and closes. That happens once for
each time all workers end, and at most 10 times in a task, so a step that needs the person
waits for them. It needs the permission to open sessions, and the budget of the task still
bounds its workers. What that session costs itself is not in the budget, as with the
terminal. It is not opened when the budget is used up: only the person raises it.

`end_workers` can carry `decisions`. They go to the project's board, and later
workers of the project get the newest ones in their prompt. Nothing of the conversation
goes anywhere by itself.

## WhatsApp and Gmail

`start_workers` takes `sources`: the `channel` and `ref` that mm's `read_channels` gave the
person's Agent. The server keeps these two and nothing else. The messages stay on the
person's computer; mm checks that it gave the reference itself.

## The words between server and mm

Feature `workers_v1`, announced by mm next to `teams_v1`.

`team_run` of an open command has three more fields for a worker:

```text
worker  true
access  "read" or "change"
seq     the highest number the prompt has
```

`POST /teams/runs/{id}` takes `seen` (integer, optional). For a worker that is `working`
the answer is 200, for everything else 204 as before:

```json
{"news": [{"seq": 4, "kind": "correction", "by": "Ana", "text": "Round each invoice before summing."}]}
```

`direct` `true` is added to a finding that was written to this worker alone; mm 0.11.0 ignores it.
`kind` is `correction` or `finding`. `news` has only what is above `seen`, oldest first,
and never what this worker wrote.

The approval request of a worker carries `seen` too, as it was when the session asked: a
correction that arrives while mm prepares the diff refuses the request.

## The view

`mm work` draws in the terminal what is recorded and changes nothing: people, their
projects and one dot for each run or open session of 7 days. Enter opens a task: its
version at the top, its workers below, and a line to each that has this version. The data
is `GET /person/work[?task=]`; piped, it prints once, and `--json` gives the data. Key `n` shows the network: who wrote to whom in
7 days, as counts, and which projects used WhatsApp or Gmail. Who does not see a project sees nothing of
it, no name and no count. There is no web page.
