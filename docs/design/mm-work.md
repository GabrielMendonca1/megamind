# mm work: the look
```text
Idea         Work hangs on threads: one from each person down to every project they work on. It is what mm records:
             who holds which work. A task hangs on its versions, and an approval is a thread that ends at you.
Signature    The graph: people above, their projects below as clusters of dots. A lit thread: work goes on there now.
             A dashed one: it did, in the last 7 days. No thread ever crosses another one.
Motion verb  Run down: a heavy stretch runs down the lit threads of each person. Nothing else moves.
The frame    The overview: names in color, threads falling to their dots, one amber line above them.
Signs        ● now  ○ • before  ◆ waits for you  ✓ done  ✗ failed  – stopped  ❯ chosen. It reads without color too.
```
| Role | For | Dark | Light |
|---|---|---|---|
| ink; soft; rule | text; what can wait; what only separates | the terminal's own; `#9AA1AC`; `#5F6672` | the terminal's own; `#5C6370`; `#9097A3` |
| live; you | work that goes on now; what waits for you, and nothing else | `#6CB0FF`; `#FFB454` | `#1B63C6`; `#955400` |
| good; bad | done and added; failed and taken out | `#74C991`; `#F27E7E` | `#1C7443`; `#B4232C` |
| code | paths, commands, names of files | `#7FD1DC` | `#0B6675` |
| people | 8 colors of their own; a dashed thread is faint | `#A99BFF` `#F58FC0` `#4FD1B5` … | `#5F45C8` `#B02671` `#08705F` … |

The terminal says if its ground is light. No boxes, no filled areas: space and columns separate. Each person has a line
for every project; with room, people stand side by side. A shared project hangs on each of their threads and says with whom.

Overview, and an approval. There the words of others stand behind a bar (↳: their line goes on), so they can not pass for
the screen; hidden letters show as [U+202E]. In "You decide", a approves with the
fingerprint (after mm approve setup) and d twice declines.
```text
ARCA                                                          ARCA › Push the changelog to main

◆ 1 thing waits for you                                       This would run
❯ Push the changelog to main   shop   Mac of Gabriel            ┃ git push origin HEAD:main

● Gabriel on megamind and agent · Leo on mainframe ·            │ what      Push the changelog to main
  Daniel on shop                                                │ on        Mac of Gabriel, in shop
                                                                │ commit    1d9e6e2aaaaaaaaaaa
Gabriel                                                         ✓ reviewed  by gpt-6.2-sol
├── megamind    ●●●••••••••••••   3 working   with Leo          │ why       Reviewed and asked for.
├── agent       ●•••••••          1 working
╰┄┄ mainframe   ••                2 runs      with Leo          ◆ You decide  Press a and confirm with your fingerprint

Leo                                                           Files
├── mainframe   ●●••••••          2 working   with Gabriel      │ A CHANGELOG.md
├┄┄ megamind    •                 1 run       with Gabriel
╰┄┄ shop        ••                2 runs      with Daniel     Changes
                                                                ╭ CHANGELOG.md
Daniel                                                          │ + Every invoice is rounded to cents before the sum.
```
A task, and a worker. With nothing to show, one sentence at the same place says why and what to do. "redone 2×": two
times there was more work after a review, because it was refused or the task changed.
```text
ARCA › Invoice totals a cent wro…  ◆ 1 thing waits for you    ARCA › Invoice totals a c… › Exa…  ◆ 1 thing waits for you

✓ done   shop   by ana                                        ✓ done   changes files
$1.21 of $3.50  ━━━━━━━━━━━━──────────────────────            has version 2 of 2

version 2, the newest                                           ╭──── redone 2× ────╮
├┄┄ ❯ Cause of the one-cent error        ✓ done    $0.36        ▼                   │
╰┄┄   Exact invoice totals, with tests   ✓ done    $0.83      ○ work ────────────► ○ review ───► ✓ accepted
                                                                3 runs, $0.65       3 runs, $0.17
version 1                                                       claude-opus-5-6     gpt-6.2-sol
╰──   Cases the tests miss               ● working $0.02
                                                              Report
What happened                                                 What changed:
```
The way of a worker replaces a line for each run. ● is where it is now, and the way back is lit while it is redone. A
worker nobody reviewed has one line. The idea of the way back is from Glyph Kit (glyph-kit.traykov.cc), no code of it.
Tried and left out: ░▒▓█ for money (says what the thin line says, louder), boxes around the steps, a figure of all
workers of a task (the threads say it), and work by day (the server sends no time of a run).

Fields to ask the server for: `at` of each run and correction (one order over all workers of a task); `title` in
`marks` (what somebody does, not only where); `at` and `expires_at` of an approval (how long it waits).

## The network

Key n, and what it shows is in [live-network.md](live-network.md). People are above, each with a bar in their color;
threads fall from it to a cluster for each project, a dot for each run or session, ● in the middle for work that goes on.
```text
 Gabriel 32                          Leo 25
 ━┯━━━━━━━━━━━━━━━━━┯━━━━━━━━━━━━━   ━┯━━━━━━━━━━━━━━━━━       │ whose it is
  │                 │                 │                        ┃ they wrote to each other
  │   • • • • •     ├──────● ●━━━━━━━━┿━━━━━━━┓                ║ 10 times or more
  │  • • • • • •    │   mainframe     ├────• • • • •           ┊ came from WhatsApp or Gmail
  ├───• ● ● ● •     │                 │   mainframe
  │  • • • • • •    ╰───────•         │
  │   • • • • •            shop       ╰───• • •
  │   megamind                             site
```
- No line touches a name. Two lines meet at a right angle, and go side by side only when there is no other way (`join` in
  lines.go looks for the way with the fewest turns and crossings).
- With nothing chosen the strongest lines are drawn, as many as the window can bear, and it says so. The arrows choose a
  cluster: then all of its own lines and nothing else, the rest faint, and below it in words who wrote to whom.
- In a small window clusters come closer, long names break at their signs, and people stand in more than one row. What
  still does not fit goes on pages of the height of the window, so that its edge cuts no cluster from its name. Each
  page has the names of its people again, and ▾ ▴ say that a line goes on there.
- Nothing moves, and the picture is made anew only when the work, the window or the choice changes.

Tried and left out: braille dots, which look more like the picture we wanted, but many fonts have them too small or too wide.
