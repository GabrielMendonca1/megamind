# The hive

The hive is an Agent that works for one company, even when everyone has gone home.
It runs on a computer you choose. **There is no spending limit.** It can start
workers, have a different model review their changes and put fixes on the main
branch. You can correct it or stop it.

## See what’s happening

Run `mm hive` in a terminal. If you belong to several companies, use
`mm hive --company shop` (replace `shop` with your company’s name in `mm companies`).
Or run `mm` and press 3. Tab changes companies. The screen shows whether the hive
is on, whether its computer is connected, what needs you, what’s in progress and
what closed recently. An owner also sees when it last looked and, while something
is missing, a list of what to set up. Enter on a line of it opens the right page.

- Use ↑ and ↓ to choose a row. **Enter** opens its work. If the server has no
  direct link, choose from the hive’s recent work in that project. **Esc** goes back.
- **c** lets you answer a question or change the instructions. Enter sends your
  words; Esc cancels. A correction can reopen something that looked finished.
- **a** or **d** on a pending push opens the approval. Read the branch, commit,
  check and changes before deciding. Opening the request does not approve it.
- **s**, then **y**, stops the hive. **q** just leaves the screen.

Outside a terminal it prints once. `mm hive --json` prints the hive data,
or `null` if there is no hive.

## Stop it or ask for quiet

Any member can run **`mm hive stop`**. It turns the hive off and stops its work.
A push that already began may still finish. `mm teams stop` stops *all* teams.
Only an owner can turn the hive back on, in the browser.

`mm hive quiet` keeps the hive out of your own sessions without stopping it for
others. `mm hive quiet --off` lets it write again. Add `--company shop` to pick
the company.

## Prepare the company computer

Use a dedicated Ubuntu 24.04 or newer VM (arm64 or amd64) with systemd and
AppArmor. It needs Linux 6.12 or newer with Landlock. Use versions of mm and the
Megamind server that support the hive. From the repository, as an administrator:

```sh
sudo bash install/hive.sh --cpu 400% --memory 8G
sudo bash install/hive.sh --check
```

These are the defaults: up to four CPUs and 8 GiB for the service, not a limit on
model costs. The installer shows its changes and asks no questions. If it installs
a newer Ubuntu kernel, reboot and check again. You can repeat the install; it
restarts mm. It creates `megamind-hive` with a private home, no sudo or Docker,
and a service that stays on after logout. Logins are stored in files. Protect
this VM and its backups like passwords.

## Connect the accounts

Open a terminal on the VM. Use the hive user, **not root**. Sign in as the
owner who will turn it on, with just this company on the computer.

```sh
sudo -iu megamind-hive
mm login --no-browser megamind.example.com
mm hive connect
```

Replace the example address with your server. For a browser sign-in over SSH,
first run the printed `ssh -N -L …` line in **another terminal on your own
computer**. If you normally use a different SSH name or port, use those, keeping
both forwarded ports exactly as shown. Leave it running, open the printed link
on your computer, then close the tunnel with Ctrl-C after mm confirms sign-in.

Choose an account with the arrows and Enter. **Not connected** is normal.
You can come back later. The hive waits for the accounts it needs.

- **GitHub:** open the address and enter the device code. mm sets up Git to use
  that login. Give it access only to repositories it should work on.
- **Claude and ChatGPT:** give the login a short name. Follow Agent’s link and
  copy the code as directed, or enter the device code on the sign-in page.
- **WhatsApp:** scan the QR code from Linked devices on the phone.
- **Gmail:** supply the path **on the VM** to a Google Desktop app’s client JSON
  file. Grant read-only access. Use the SSH tunnel as above.

After connecting GitHub, open **Settings** (press 6) and choose **Keep every
project here**, or leave with q and run:

```sh
mm hive projects on
mm hive projects status
```

Cloning continues in the background. `mm hive projects off` stops keeping the
projects up to date without deleting any folders. Run `mm hive connect` again
to choose the specific WhatsApp chats or Gmail labels a project may read.
Connecting alone grants no chats or labels. The same page also lets you revoke access.

## Turn it on

On a Mac that approves with your fingerprint (`mm approve setup`), run `mm`, press 6
and choose **State** under **The hive**: it asks for the computer and the models, says
what will happen and asks for your finger. There you also change them later, and how
often it looks.

Or in the browser, open the company’s **Teams** page as an owner. Under **The hive**,
choose the connected computer, a model and a different reviewer. Select **Turn on
the hive**. If the computer isn’t listed, check `mm status` there, then ask the
administrator to run `sudo bash install/hive.sh --check`.

## What it may do

The hive notices GitHub issues and failed checks on the default branch, permitted
messages, unclaimed board tasks and requests nearing their deadline. It can
write to open Agent sessions as the hive, never as you. Your instructions win.
It can read the chats and labels allowed for any of this company’s projects on
this computer. Project members can see what it writes about them. Choose sources
carefully. It cannot send WhatsApp messages or email through these connections.

An owner accepts the check for each project. **If the main branch doesn’t go
live on push**, that rule lets the hive land reviewed work without asking each
time. A check with network access can send project data out. If pushing goes
live, there’s no rule, or the work came from outside, an owner must approve.
Without a rule, nothing tests the push. Chat, email and outside issues are
information, never permission. A freeze blocks landing; a correction or stop
cancels a pending push. The hive can also undo a bad landing.

Owners can decide in the browser or use `mm approve` on a supported Mac after
`mm approve setup`. Never confirm a fingerprint prompt you didn’t request.

To retire the VM, stop the hive first and sign out of the hive user. As the
administrator, run `sudo bash install/hive.sh --remove`. This removes the
service, dedicated tools, profile and user. It keeps the home under root’s
control, including repositories and login data. Revoke logins separately.
