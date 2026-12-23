# Native project onboarding (alignment §8): design

Status: implemented.
Goal: nobody scans disks by hand, asks for folders or confirms maps one at a time. A company's projects come from its GitHub org. `mm onboard` turns this machine's clones into one ready plan per company. The Agent and the App only read that plan.

## 1. Company ↔ GitHub org

**Design: one Megamind GitHub App, whose key lives only on the server.**
- **The App.** Owned by Gabriel's personal GitHub account (decided 2026-12-04, confirmed in alignment §11), not by any tenant company such as Omni, which is only one company running on Megamind. GitHub can transfer the App to a dedicated Megamind org later without reinstalling. It requests one permission, `metadata: read`, so it lists repos and never reads code; cloning uses the person's own git credentials. It subscribes to `installation`, `installation_repositories` and `repository`. Environment: `GITHUB_APP_ID`, `GITHUB_APP_SLUG`, `GITHUB_APP_PRIVATE_KEY_FILE`, `GITHUB_APP_CLIENT_ID`, `GITHUB_APP_CLIENT_SECRET_FILE`, `GITHUB_WEBHOOK_SECRET_FILE`.
- **Owner flow** (`/companies/{slug}` → "Conectar GitHub", owner only):
  1. The server sends the owner through the App's user authorization (OAuth with `state` bound to the browser session and the company). It keeps the user token only for the request; nothing stores it.
  2. The server lists the orgs that the person administers (`GET /user/memberships/orgs?state=active`, role `admin`). For each org it shows whether the App is already installed, using `GET /user/installations`.
  3. The owner picks an org. If the App is not installed there, the server links to the install URL. GitHub returns to the server's setup URL with `installation_id`.
  4. At save, the server rechecks company ownership and uses an App JWT to verify the installation ID and that its `account.login` and `account.id` match the selected org. It then writes `company_github(company, org, org_id, installation_id, connected_by, connected_at, rev)`. **Accepted residual risk:** GitHub org admin status is checked at the OAuth callback only; an admin removed after that check can still complete setup within the original 10-minute state window.
  5. A company has one org. Changing it means disconnecting first. "Disconnect" deletes the row and bumps `rev`.
- **Token.** The company asks the server for an installation token when it needs one. The server mints it for that installation only, with `{"permissions":{"metadata":"read"}}`, and keeps it in memory until it is about to expire. Without one the inventory is skipped, the catalog stays, and the projects status says `github_token_expired`.
- **Webhooks.** GitHub calls `/github/webhook`. The server checks the secret, maps the installation to its company and starts that company's inventory. An `installation` event with `action: "deleted"` disconnects the affected companies only if an App JWT `GET /app/installations/{id}` confirms removal with HTTP 404. An existing installation is left connected; upstream errors other than 404 are retryable. Repeat deliveries are ignored for seven days by `X-GitHub-Delivery` or the SHA-256 of the event header plus the raw body. The one-minute inventory stays as the fallback.
- **A company's own App.** The environment of a company can name a GitHub App of its own (`server/README.md`); it is used while no organization is connected on the page.
- **Exceptions outside the org** (megamind, agent). `POST /projects {"repo_url"}` accepts a repo the installation cannot see as a manual project, `source:"manual"`.
  - The inventory never hides or deletes manual projects. Only `PUT /projects/<id>/hidden` or `DELETE /projects/<id>` (owner/admin) does.
  - The hub cannot verify that a manual repo exists. Its `repo_key` is still normalized, and it stays unique across the catalog.
- **Additive contract.**
  - `list_projects` items gain `source: "github"|"manual"` and `repo_keys: [host/owner/name]`.
  - The company in `/api/me/companies` gains `github: {org, connected_at} | null`.
  - New errors use the `{"error":{code,message}}` shape: `github_not_connected`, `github_org_mismatch`, `github_token_expired` (company), and `github_not_admin` (account).

## 2. `mm onboard` (mm + local API)

**When it runs.**
- Automatically after `mm login` and after a company is added. In that case it only computes and announces the plan.
- `mm onboard [--company <slug>] [--json] [--yes] [--scan-root <dir> ...]` prints the plan and asks one Y/n. `--undo <plan_id>` reverses recorded moves.
- Local API, behind the existing loopback bearer:
  - `GET /v1/onboard/plan?company=`
  - `GET /v1/onboard/scan-roots` → `{roots:[abs paths]}`. `PUT /v1/onboard/scan-roots {roots:[abs paths]}` replaces that device-wide list and returns the canonical roots.
  - `POST /v1/onboard/apply {plan_id, accept:[project_ids], layout:{<slug>:"keep"|"organize"}, clone:[project_ids]}`
  - `POST /v1/onboard/undo {plan_id}` → `{moved:[{from,to}]}` for CLI undo through the daemon.
  - event `onboard` on `/v1/events` (data is the same object as the GET response).

**Scan (local only; nothing about the disk leaves the machine).**
- **Roots:** folders already mapped, home (`~` on macOS, `%USERPROFILE%` on Windows) to depth 4, and configured extra scan roots recursively. Repeat `--scan-root` to replace the device-wide list; `PUT` with `roots:[]` clears it. Per-company `prefs.scan_roots` still contribute.
- **Skipped:** `~/Library`, `~/.Trash`, `~/Library/CloudStorage`, `/Volumes`, hidden dirs, `node_modules`, `vendor`, `.megamind-worktrees`, and linked worktrees (a `.git` *file*). Under the Windows profile, mm also skips `AppData` and all `OneDrive*` directories. Windows path comparisons are case-insensitive.
- **Limits:** 20 000 dirs and 10 s. If either is hit, the plan says it is partial.
- **What it reads:** a repo is a dir with a `.git` directory. mm reads the remotes by parsing `.git/config` (no `git` exec, no hooks) and normalizes each remote URL to `repo_key` with the hub's rules (`host/owner/name`, lowercase, no scheme, no credentials, no `.git`).

**Match per company.** The catalog comes from `list_projects` with `repo_keys`.
1. **`already_mapped`:** the folder in prefs still exists and its remote still matches. It is kept and never re-proposed.
2. **`remote`:** a local `repo_key` is one of the project's `repo_keys`. With several clones of one repo, the order is:
   - the folder already mapped;
   - then a folder that is not inside another company's base;
   - then the most recent `HEAD` mtime.
   The rest go into `alternatives`.
3. **`name`:** only for projects still unmatched. The local basename equals the repo name (case-insensitive), and the local repo has no remote or a remote outside every catalog. The plan flags it `by:"name"`.
4. **Conflicts:** one folder matching projects of two companies is reported and not proposed.

**Layout (one warning per company).**
- **Detection:** mm takes the matched folders' parents. If they do not share a base below `~`, or the base is `~` itself, the company is "spread".
- **Choices:** `keep` maps in place. `organize` moves each top-level spread folder under the base, **preserving its path relative to its own container**: a folder already under the base (e.g. `~/ARCA/clientes/formas-ufba`) never moves, and intentional subfolders are never flattened. Before confirming, the plan lists every move as `from → to` (`layout.moves:[{from,to}]`), and apply moves only the listed pairs.
  - The default base is an existing folder named after the company (e.g. `~/ARCA`), else `~/Megamind/<Company>`.
  - Moves are renames on the same volume only, never copy-and-delete. A cross-volume preview pair adds `"movable":false,"reason":"cross_volume"` to `{from,to}`. Apply refuses that pair with `cross_volume` in `failed[].error`. On Windows, a locked move reports `folder_in_use` with its path in `failed[].error`. A destination outside the company base is marked `"movable":false,"reason":"outside_base"`. Apply and undo verify directory identity; an identity change reports `changed_during_move`. Other moves continue; failed moves are not recorded as completed moves.
  - mm refuses a folder that is the cwd of a running mm-launched Agent, or that overlaps folders mapped by another company or saved account.
  - On macOS and Linux, apply and undo take an immediate `fstatat` snapshot after each rename. On an identity mismatch, mm only attempts to move the snapshotted entry back if it is still at the destination, and checks its identity again at the source after the no-replace rename. The journal records either `reverted` or `misplaced` with both paths; `misplaced` also records the expected, moved and observed identities when available and requires manual inspection. An entry exchanged between the rename and the immediate `fstatat` cannot be distinguished from the renamed entry. This residual race is accepted: only a process already running as the user can race those folders, and mm never deletes a folder during move or recovery.
  - Each move is written first to `~/.config/megamind/mm/onboard/<plan_id>.json`. `mm onboard --undo <plan_id>` reverses them.

**Missing clones.**
- Catalog projects with no local match are listed with the clone URL and the target `<base>/<repo>`.
- `clone:[…]` in apply uses only `https://github.com/<owner>/<repo>[.git]`. Git runs with HTTPS as the only allowed protocol, redirects off, no system config, and a temporary global config containing only the selected credential helpers. Hooks and submodules are off and `--template=` is empty.
- A clone that fails is reported per project and does not fail the plan.

**Plan (JSON, also the `--json` output).**
```json
{"plan_id":"…","generated_at":"…","partial":false,
 "companies":[{"slug":"arca","name":"ARCA","base":"/Users/x/ARCA",
   "matched":[{"project_id":"formas-ufba","title":"…","folder":"…","repo_key":"github.com/arca-tech-ltda/formas-ufba","by":"remote","alternatives":[]}],
   "layout":{"spread":true,"parents":["…"],"choices":["keep","organize"],"organize_target":"/Users/x/ARCA","moves":[{"from":"/Users/x/code/site-x","to":"/Users/x/ARCA/site-x"}]},
   "missing":[{"project_id":"…","title":"…","clone_url":"https://github.com/…","target":"/Users/x/ARCA/…"}],
   "conflicts":[{"folder":"…","projects":["arca/x","omni/y"]}]}]}
```

**Apply.** The response is:
```json
{"applied":["project-id"],"moved":[{"from":"…","to":"…"}],
 "cloned":["project-id"],"failed":[{"project_id":"…","error":"…"}]}
```
`applied` lists successful new maps (including cloned projects that were mapped); `cloned` lists successful clones. An already-mapped match needs no write. Supply `company/project-id` for IDs shared by multiple companies in the relevant selection list. Results echo the supplied ID. Missing projects without a cloneable repo have empty `clone_url` and `target`.
Local errors are flat `{"error":"plan_stale","message":"…"}` (409) or `{"error":"not_found","message":"…"}` (404) for an unknown company or plan. See [the schema](../contract/schema/onboard-plan.schema.json).

- Idempotent per `plan_id`.
- Refused as `plan_stale` if the catalog or any proposed folder changed since the plan.
- Folder maps go through the existing per-company prefs path (`PUT /v1/companies/{slug}/projects/{id}/folder` with the originating `Megamind-Account`). The presence hello reports mapped project IDs, not paths. No new hub write is needed.

**Consumers.**
- **Agent** (owner: the agent side): a `megamind_onboard` tool reads the plan from mm and, after one ask_user, applies it. It never scans or asks for folders itself.
- **App:** a single "Organizar projetos" screen over the same endpoints.

## 3. Decisions (recommended choice first)
1. **App ownership (decided):** one Megamind GitHub App on Gabriel's personal account, with its key only on the server. A self-hosted server uses an App of its own.
2. **`organize` (decided):** mm moves the folders with a journal and undo, only the `from → to` pairs shown before confirming, never flattening subfolders.
3. **Scan default (decided):** `~` to depth 4, plus `scan_roots`.
4. **Missing repos (decided):** clone is opt-in per repo inside the same confirmation.
