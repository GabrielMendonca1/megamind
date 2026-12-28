# mm work: the look
```text
Idea         Work hangs on threads: one from each person down to every project they work on. It is what mm records:
             who holds which work. A task hangs on its versions, and an approval is a thread that ends at you.
Signature    The graph. A lit thread: work goes on there now. A dashed one: it did, in the last 7 days. No two threads
             run into one; where two cross, the one going down stays whole.
Motion verb  Run down: a short heavy stretch runs down each lit thread to its work. Nothing else moves.
The frame    The overview: names in color, threads falling to their dots, one amber line above them.
Signs        ● now  ○ • before  ◆ waits for you  ✓ done  ✗ failed  – stopped  ❯ chosen. It reads without color too.
```
| Role | For | Dark | Light |
|---|---|---|---|
| ink; soft; rule | text; what can wait; what only separates | the terminal's own; `#9AA1AC`; `#5F6672` | the terminal's own; `#5C6370`; `#9097A3` |
| live; you | work that goes on now; what waits for you, and nothing else | `#6CB0FF`; `#FFB454` | `#1B63C6`; `#955400` |
| good; bad | done and added; failed and taken out | `#74C991`; `#F27E7E` | `#1C7443`; `#B4232C` |
| code | paths, commands, names of files | `#7FD1DC` | `#0B6675` |
| people | 8 colors of their own; a dashed thread is 60% of its color | `#A99BFF` `#F58FC0` `#4FD1B5` … | `#5F45C8` `#B02671` `#08705F` … |

The terminal says if its ground is light. No boxes, no filled areas: space and columns separate. Names stand side by
side when all fit and few threads cross. Else each person has a line for every project below, and nothing crosses.

Overview, and an approval. There the words of others stand behind a bar (↳: their line goes on), so they can not pass for
the screen; hidden letters show as [U+202E]. The key to approve will stand in the line "You decide".
```text
ARCA                                                          ARCA › Push the changelog to main

◆ 1 thing waits for you                                       This would run
❯ Push the changelog to main   shop   Mac of Gabriel            ┃ git push origin HEAD:main

● Gabriel on megamind and agent   Leo on mainframe              │ on        Mac of Gabriel, in shop
  Daniel on shop                                                │ commit    1d9e6e2aaaaaaaaaaa
                                                                ✓ reviewed  by gpt-6.2-sol
            Gabriel            Leo                 Daniel       │ why       Reviewed and asked for.
               │                │                     │
    ╭──────────┼┄┄┄┄┄┄┄┄┄┄┄╮    ┃            ╭─━━━────┤         ◆ You decide, in the browser. Nothing runs before that.
    │          │     ╭┄┄┄┄┄┆┄┄┄┄┼┄┄┄┄┄┄┄╮    │        ┆
    │          ┃     ┆     ┆    ┃       ┆    │        ┆       Files
   ●••       ●●●•••  •     ••  ●●•      ••  ●••       ••        │ added     CHANGELOG.md
   •••       ••••••            •••          •••
   ••        •••••             ••                             Changes
  agent      megamind     mainframe      shop        site       ╭ CHANGELOG.md
1 working    3 working    2 working    1 working    2 runs      │ + Every invoice is rounded to cents before the sum.
                                                                │ - old
```
A task, and a worker. When nothing new comes, the top says ✗ why, what to do and how old the rest is.
```text
ARCA › Invoice totals a cent wro…  ◆ 1 thing waits for you    ARCA › Invoice totals a c… › Cau…  ◆ 1 thing waits for you

✓ done   shop   by ana                                        ✓ done   only reads
$1.21 of $3.50  ━━━━━━━━━━━━──────────────────────            has version 2 of 2

version 2, the newest                                         ○ work    $0.36   claude-sonnet-5-6
├┄┄ ❯ Cause of the one-cent error        ✓ done      $0.36
╰┄┄   Exact invoice totals, with tests   ✓ done      $0.83    Report
                                                              What changed: nothing in the project (investigation only;
version 1                                                     git status clean). Report updated for the correction:
╰──   Cases the tests miss               ● working   $0.02    accounting's rule is round EACH amount to cents, half up,
```
Fields to ask the server for: `at` of each run and correction (one order over all workers of a task); `title` in
`marks` (what somebody does, not only where); `at` and `expires_at` of an approval (how long it waits). `?` shows the keys.
