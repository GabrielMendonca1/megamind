# Host Megamind for your team

One program, one container, plus Caddy for https. It needs about 100 MB of
memory. Nothing here talks to us.

You need a Linux server with Docker, and a DNS record (`megamind.acme.com`)
that points to it.

```sh
cd deploy/selfhost
cp .env.example .env
$EDITOR .env                      # DOMAIN; e-mail if you have it
docker compose up -d --build
docker compose exec megamind /megamind company add acme --name "Acme" --owner ana@acme.com
```

The last command prints a sign-in link for the first owner. It works once, for
15 minutes. Open it, and you are in.

**Invite people** on the company page. With e-mail configured they get the
invitation and sign in with a code. Without it, copy the invitation link to
them, and print a sign-in link for each: `docker compose exec megamind
/megamind login-link bob@acme.com`. After that they can set a password in
"Meu Megamind".

**Connect a computer** (the server shows these commands too):

```sh
curl -fsSL --max-redirs 0 https://megamind.acme.com/install.sh | sh     # Mac, Linux; Windows: irm -MaximumRedirection 0 …/install.ps1 | iex
mm login https://megamind.acme.com
```

`mm` is signed by the Megamind project and comes from its GitHub releases, where
it also gets its updates. For a team without access to GitHub, put a release in
`./mm`: a `latest` file with the version, and a folder with that version's files
(`docs/mm-releases.md`). The installer then uses your address only; to update,
refresh the folder and run it again.

## Look after it

- **Backup.** The server makes one a day and keeps seven, in `backups/` of the
  `megamind_data` volume. That does not survive the loss of the disk, so copy
  them to another machine, for example every night:
  `docker compose cp megamind:/data/backups ./`. To go back, stop the server and
  extract one into the empty volume (`server/README.md`).
- **Update.** Get the new version and run `docker compose up -d --build`. The
  databases update themselves at the start. Before it, run
  `docker compose exec megamind /megamind backup`.
- **Database page.** `docker compose exec megamind /megamind admin acme
  --listen 0.0.0.0:8091` opens it at `http://127.0.0.1:8091/_/` on the server
  until you stop the command. From your computer:
  `ssh -L 8091:127.0.0.1:8091 your-server`.
- **All settings and commands:** [`server/README.md`](../../server/README.md),
  or `docker compose exec megamind /megamind help`.

## Without Docker

Build it (`cd server && go build -o megamind ./cmd/megamind`, Go 1.26) and run:

```sh
MEGAMIND_URL=https://megamind.acme.com MEGAMIND_DATA=/var/lib/megamind MEGAMIND_LISTEN=https ./megamind serve
```

`MEGAMIND_LISTEN=https` listens on ports 443 and 80 and gets its own
certificate. Behind your own proxy, leave it out: the server listens on
127.0.0.1:8090.

## Try it on your computer

```sh
printf 'DOMAIN=localhost:8443\n' > .env
HTTP_PORT=8080 HTTPS_PORT=8443 docker compose up -d --build
```

Caddy uses a certificate of its own, so the browser warns about it.
