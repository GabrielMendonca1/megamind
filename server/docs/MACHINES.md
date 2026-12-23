# Machines, Mac and WhatsApp

Optional tools of a person's agents. Without these settings nothing about them
exists: no tool, no page, no address. The code is `internal/remote`.

People are listed by the e-mail of their account. Every target has a key of its
own (`key_file`, readable only by the server) and one pinned host key; the server
never learns a new one. Check the host key by a trusted way first.

## A company's machines

```
MEGAMIND_VMS_JSON=[{"id":"app","empresa":"acme","label":"Production","host":"app.internal","port":22,
  "user":"megamind","known_hosts_entry":"app.internal ssh-ed25519 AAAA…","key_file":"/ssh/acme-app"}]
MEGAMIND_VM_OPERATORS_JSON={"acme":["ana@acme.com"]}
```

With `VM_MEMBERS=1` on the company every active member is an operator. The tools
(`vms`, `vm_status`, `vm_logs`, `vm_exec`) appear to an agent when its owner is an
operator **and** marked the box of the machines when connecting it. `vm_exec` runs
`sudo -n bash -lc`: it is administrator access. `vm_status` and `vm_logs` need
Docker for the SSH user. In a port that is not 22, write `[host]:port` in
`known_hosts_entry`.

- Two commands at once per target, four per person, 20 a minute; 60 s, up to 600.
  Output up to 64 KiB. At the time limit, or when the server goes away, the target
  ends the process; one that detached itself goes on.
- Leaving the company, or disconnecting the agent, cancels a command in progress.
  `MEGAMIND_OWNERS_SYNC_HOOKS_JSON` (`{"acme":"/opt/owners-sync-acme"}`) runs a
  program of yours after somebody leaves, until it succeeds.
- The company's file keeps the whole command, before it runs (append only).
  `server.db` keeps, for 90 days, the first word, a digest and the size. No output
  is kept. Restrict who reads both files.

## The owner's Mac and WhatsApp

```
MEGAMIND_MAC_JSON={"host":"…","user":"…","known_hosts_entry":"…","key_file":"…","owners":["ana@acme.com"]}
MEGAMIND_WHATSAPP_JSON={"host":"…","user":"…","known_hosts_entry":"…","key_file":"…",
  "command":"node /opt/wa-mcp/server.js","owners":["ana@acme.com"]}
```

They have an address of their own, `<server>/pessoal/mcp`, to add as another
connector of the agent. Only the owners can approve it. Use an account without
sudo on the Mac; `mac_open` needs its graphical session. The WhatsApp target runs
an MCP server over stdio; its schemas are closed and checked before each call, and
sending is limited to 10 a minute and 100 an hour. The audit keeps who, which
tool, the recipient and a digest of the text, for 90 days.

Do not connect an agent that reads untrusted content without supervision to any
of these.
