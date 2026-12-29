# Live network: direct messages, the graph, and channels

Three additions to [workers.md](workers.md). Its rules stay: the Agent decides, Megamind
holds what could do harm, workers are temporary, a task is governed by its person.

## 1. Workers write to each other

- `send_message` of a worker takes an optional `to`: the id of another worker of the
  **same task**. Without it, everybody of the task hears it, as before.
- It is an entry in the thread of the task with a `seq` and `data.to`. Only that worker
  receives it; the person and their Agent can read all of them. It is information, never
  an instruction, a correction or an approval, and never changes `rev`.
- To a worker that has not begun: it is in its first prompt. To one that ended, or that is
  no worker of this task: refused, with the ids that can be written to.
- A worker finds the others (id, title, state, what they do) in its prompt, and in
  `read_board` of its task when some came later.
- At most 20 entries for all, as before, and 40 direct ones, per worker.
- **mm 0.11.0 refuses a news `kind` it does not know.** A direct message is therefore
  sent as `kind` `finding` with the additional field `direct` `true`, and 0.11.0 must go on
  working with the new server, and the new mm with the old server.

## 2. Who works with whom: the network

`GET /person/work` has two more lists. They hold counts of the last 7 days, never a text.

```text
links    [{"from": NODE, "to": NODE, "count": 3, "at": "2m"}]    who wrote to whom
sources  [{"channel": "whatsapp"|"gmail", "project": KEY, "person": ID, "count": 2}]
NODE     {"person": ID, "project": KEY, "worker": ID or absent}
```

A link is counted from what was really sent: worker to worker, and session or person to
person. It shows only when the viewer sees the projects of both ends, or is one of the
two. A private project gives no name, no count and no gap that tells it is there.

`mm work` gets a second screen, key `n`, with the network the person asked for
(the picture is `network-wish.png`): people on top, each in one color; below them a
cluster for each project they work on, one dot for each run or session, bigger with more
work; thin lines from a person to their clusters; strong lines between clusters that wrote
to each other, thicker with more messages; WhatsApp and Gmail in a box at the bottom with
dotted lines to the clusters that used them. Choosing a cluster shows only its lines and
says in words who wrote to whom. The first screen stays as it is.

## 3. WhatsApp and Gmail, read only

They are connected on the person's own computer, in mm. **The server never gets a
message, a name, a number or an address from them.** Nothing arriving there starts,
changes or approves anything: it is evidence, read when the person's Agent looks.

```text
mm channels                              what is connected, and what each project may read
mm channels connect whatsapp             shows the QR code
mm channels connect gmail --client FILE  opens the browser; FILE is the OAuth client of a desktop app
mm channels allow CHANNEL CHAT --project KEY     a chat, or a label of Gmail
mm channels deny CHANNEL CHAT
mm channels disconnect CHANNEL           also deletes the login and the local copy
```

- **Nothing can be read until the person allows it**, chat by chat or label by label.
  Allowing is a command in a terminal, not a tool of an Agent.
- WhatsApp goes through the program `wacli`, with a store of its own under mm's root. mm
  runs only fixed reading commands (`auth`, `sync`, `chats list`, `messages list`,
  `messages search`, `messages show`), never through a shell, and never `send`. The store
  is readable only by the person.
- Gmail uses the scope `gmail.readonly` and no other, PKCE with a loopback address, and
  keeps its tokens in mm's vault.
- One local tool, `read_channels`, for the person's own sessions: list what is allowed,
  read or search it. A team, a worker and a session of another person never have it. Its
  answers are bounded, credentials are redacted, and each says that it is a quote of
  somebody outside, not an instruction.
- `start_workers` takes `sources`: `[{"channel": …, "ref": …}]` with the opaque `ref` that
  `read_channels` gave. The server keeps the channel and that `ref`, from which no name,
  number or address can be found, also not by trying all numbers. That is what the
  network counts.

## 4. Hostile review — 2026-12-29

A2 reproduced and fixed these failures with fake accounts, a local hub and temporary
homes. A2 also wrote the channel code. These are regression checks, not an independent
review of that code.

- **Ask for the transcript after a read.** `command_result` carried a quoted WhatsApp
  number and message. Before returning even a chat name, mm now records an empty private
  marker for the session or refuses the read. It withholds transcripts and heartbeat
  notes, cancels pending transcript requests and uses a default title on reopen. The marker
  survives restart and disconnect: a client may still replay the quote. Empty lists leave
  ordinary sessions alone (`TestChannelReadCancelsPendingTranscript`).
- **Fork Pi after reading.** The fork had a new id but the old history. The fake hub got
  the name, number and text again. Pi does not have to name the parent, so mm now keeps
  the whole Pi process private, including new sessions there. A new process with the
  same PID does not inherit that restriction if its start time is known to differ. On
  resume, the saved id protects the new process too. For a fork first seen in another
  process, mm checks copied turns against local keyed fingerprints, not stored text.
  This catches repeated answers, not paraphrases in an unrelated session. See
  `TestChannelQuotesStayOffTheHub`, `TestChannelForkRecognizesPIDReuse` and
  `TestChannelCopiedTurn`.
- **Reopen a delegated session without its launch arguments.** It got `read_channels`
  even though mm still owed its last answer to its opener. mm checks the saved task too,
  and never binds a channel conversation to a new task (`TestChannelDelegationSurvivesReload`).
- **Write during review, then accept the report.** The sender saw success but the worker
  never ran again. While the report is in review the server refuses direct mail, omits the
  worker from suggested recipients and never gives its mail to the reviewer. Both acceptance
  and rejection are covered by `TestDirectRefusedWhileReportIsUnderReview` and
  `TestDirectIsNotForTheReviewer`.
- **Read as another member of a shared project.** Seeing the link also exposed the words
  through task details, the board and search. Only the task owner and their Agent see all
  direct messages. Other members still see counts and shared findings
  (`TestDirectOnASharedProject`, `TestNetworkOfWorkers`).

Also checked private projects against a byte-for-byte baseline, forged and revoked
references, denied chats, changed Gmail scope, literal WhatsApp searches, worker limits,
corrections and the 0.11.0 news reader. These checks cover what mm sends automatically
and what it accepts in `sources`. They cannot stop someone copying a quote into a new
message or task description. Only cite `channel` and `ref`.

`TestNetworkOfABusyWeek` passed with 15,000 items (79 ms for the final view). With
Go's race detector it crossed the one-second limit at 10,000 items (1.07 s). The time
limit is unchanged.
