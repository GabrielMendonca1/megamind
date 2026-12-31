# Teams

A team is an address with a job, a memory and an optional daily limit. A message
to `@name` wakes it: mm opens an Agent session, which reads the team's memory,
does the work, saves what it learned and closes. The lead is the first team. A
person, another team, a schedule and another app all wake a team the same way.

## What it is made of

| Part | What holds it |
|---|---|
| The team and its settings | `teams`, the one new table |
| A message to a team | a task on the board (`items`, `place` `board`) with `data.team` |
| One session of a team | a *run*: the ask of an `open` command, as `start_session` makes, with `data.task` |
| An act that needs a person | an ask with `place` `approval` |
| Who runs the session | mm's headless host, one per command id |

```
teams(name, job, project, owner, device, model, reviewer, limit_usd, web,
      schedule, schedule_text, tz, memory, enabled, fired_at, created, updated)
```

`owner` is the person whose computer (`device`) and Agent account run the team.
Money spent is never stored on the team: it is the sum of today's runs.

## The life of a task

1. A message makes the task. The poster hears its end as for any board task.
2. The server starts a run when the team is on, has no live run, has money left
   today and its computer is connected. One run per team at a time.
3. A run ends with a report, or because its turn ended, it failed, its process
   died, or mm stopped it at the limit. mm then closes the session and tells the
   server what it measured: cost, model, commit and memory.
4. What comes next depends only on what is stored:
   - tasks or approvals it asked for are open: it sleeps until they end;
   - it reported and the team has a reviewer: the next run is a review, by the
     reviewer's model, in a fresh copy at that commit. A refusal goes back to the
     team with the findings, three times at most;
   - it reported and the review passed, or there is no reviewer: the task ends;
   - it stopped without a report: another run continues in the same copy, three
     times in a row at most, later each time. A model that is away is no such try:
     it is asked again, at most once an hour, and the thread says so;
   - somebody wrote in the thread while it worked or was reviewed: the report waits,
     and another run reads that first;
   - it reached the limit: it goes on when there is money again.

A run that is cancelled, by a person or because the settings changed, still costs
until its mm closed it. The next one waits for that word, two minutes at most.

Each run is a new session with the team's memory. `local_heir.go`, which reopens
an ended session, is not used: it continues one conversation, whose cost grows with
everything said before, and a team's work is kept in its memory, thread and copy.

What fails for one team is undone and logged for that team only.

A schedule is a cron line in the team's time zone. Once a minute the server
posts its text to the team; one missed while the server was down is posted once.

## What a team can reach

The limits are outside the Agent, in mm and in the server.

- **Shell.** Its only shell runs in a box (`node/internal/box`): it reads its own
  copy of the project and the installed tools (on Linux, of `/opt` only what `PATH` names), writes only its own folder, and has
  none of the person's files, keys or logins. Without `web` it reaches only this
  computer. Where the system has no box, a team does not start.
- **Agent.** It starts with a profile of its own: the person's login and models, and
  none of their extensions, MCP servers, skills or instructions.
- **Copy, not worktree.** A repository's `.git` holds hooks and settings that run
  as the person later, so a team gets a clone, and an approved
  command a repository of its own. mm takes only commits out of it, as
  a branch `team/<team>/<task>`, and runs no Git of its own in the copy. A reviewer has
  another copy and another home, so nothing the work left there changes what it sees.
  A team has one home for each project. Leaving a private project also clears its
  memory, and waits until its open tasks end.
- **Megamind.** Its session has its own token for mm's API, which reaches its own
  session and five tools of its own company: read_board, send_message,
  delegate_task, reply_request, request_approval. No tool changes a team. It reads the
  board as the whole company does, not with its owner's eyes; only a team of a private
  project sees that project, and what it writes stays there.
- **Settings and approvals** need an owner signed in with a browser. A computer's
  credential, which agents use, is refused. An approval can also be given in the terminal,
  see below.
- **Stop** is the exception, because it is the safe direction: `mm teams stop`
  ends the sessions on this computer at once, with what they left in the background,
  and turns every team off. What was
  approved and has not begun does not begin.

## Approvals

Merging, deploying and writing to anyone outside need credentials, which a team
does not have. It asks with `request_approval`: a command, and why. The owner sees
the command, the commit, its changes and whether it was reviewed, and approves the
digest of exactly that. mm, not the team, then runs the command once in a
repository made for it: that commit is checked out, the team's branch names that
commit whatever the team did since, and other teams' branches are not there. The
person's remotes, settings and hooks apply, also those Git takes only in the
project's folder. A command that names by its id a commit outside the history of the
approved one is refused before anybody is asked. What it changed
in branches and tags comes back to the project; a branch that is checked out there or
has other commits stays, and the output says so. The team is woken with the output. If mm stops in the
middle it is never run again: the team is told that nobody knows how it ended.

**In the terminal.** `mm approve` shows the same request. A yes there is signed by a key in
the Mac's security chip (`node/internal/presence`), which signs only after the person's
fingerprint or password, so an Agent that has the whole account still cannot make one. The
signature covers the company, the computer, the request and its digest. `mm approve setup`
makes the key once, and the person lets it in on the Teams page, signed in, when the page
and the terminal show the same code. A no needs no proof, because it only stops something.
Elsewhere (Linux, Windows, a Mac without the chip) the browser stays the way. mm carries a
small helper for this that only a Mac can build (`node/presence.sh`); releases need it.

What is left: a program of the person's account could show its own fingerprint question
with another text. Confirm only when you just asked for it.

## What a team writes

A report has three parts, checked by mm: `What changed:`, `Proof:` and `Needs:`.

## What it does not protect against

- **The owner's own computer is trusted.** Cost, model, commit and diff are what its mm
  says. An Agent of the owner outside a team, which has their whole account, could say
  something else with the computer's credential. It still cannot approve: that needs the
  browser or the person's fingerprint, and the approved command and commit are checked again before they run.
- **Services on this computer.** On macOS the box cannot tell a server the team started
  from another one on 127.0.0.1, so a database without a password there can be reached.
- **The last answer.** The limit is looked at every two seconds, and by the session itself
  after each turn, also while mm is stopped. An answer that has begun is paid: a session
  can end a little over it.
- **A process that hides.** Stop ends the process group of every command. A program that
  makes itself a new session leaves that group and goes on, still in the box.
- **Systems.** The box needs macOS, or Linux 6.12 or newer with Landlock. Approved
  commands need Git 2.41 or newer. Windows runs no teams.
- **No local servers on some Linux.** Where user namespaces are off or restricted, as on
  Ubuntu 24.04, a team without web has no TCP at all, not even to a server it starts
  itself. Tests that need one fail there.
