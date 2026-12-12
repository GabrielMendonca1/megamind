# Owner consent for an existing connector (T2.9 / T3.8)

Addendum to the [Directory Contract](directory-contract.md), especially the hub paths and the distinction between membership roles and operator scopes in §5.

## Desktop entry point

For the per-company **Dar autoridade de dono ao Claude** button, open
`<company.origin>/static/owner-consent` in the system browser. Use `origin` from
`/me/companies`, not the central site origin or the company API prefix.
If the app already knows the connector's OAuth `client_id`, it may append
`?client=<url-encoded-client-id>`. The hint only preselects an eligible connector;
it does not grant anything. The app does not send a token in the URL, impersonate
the connector, or start an OAuth authorize request.

## Selection and grant

- The page uses the company's normal account-login session in the browser
  (PocketBase auth store). If absent or expired, sign in through the normal hub
  login in a separate tab and return to review the selection. An active directory
  member is required even on a hub whose general member gate is not yet enforced.
- A selectable client must have a redeemed credential for the signed-in user and
  this hub's MCP resource: a non-revoked OAuth device with an unexpired access
  token or an unused, unexpired refresh token. DCR alone, an unredeemed code, a grant
  without a usable credential, and another user's credentials are insufficient.
  The desktop `hub-<slug>` client is excluded. The same client registration can
  be authorized by multiple users without sharing their grants.
- The picker displays the DCR name, callback hosts, client ID, registration date
  and the latest recorded MCP use for this user's eligible credentials. Names
  and callback hosts are client-supplied metadata, not verified vendor identity;
  the hub does not auto-detect or choose Claude by name. Registrations predating
  this addendum have no exact registration date and display **não registrado**.
  New registrations record it separately from the mutable last-use timestamp.
- An explicit confirm creates or replaces the same T2.9 grant keyed by
  `(actor, oauth_client_id)`, with `scopes: ["owner"]`, `created_via: "consent"`
  and expiry 90 days after confirmation. Confirming again renews it. As in
  OAuth consent, replacement does not preserve previous optional scopes. The
  connector's already-issued token sees the grant on its next authorized
  operation; no token issuance, scope semantics, or membership roles change.
- The same page lists this actor's operator grants with their scopes, expiry and
  revocation date. Revoke uses the existing grant revocation behavior, even if
  the client is no longer eligible to receive a grant. It does not revoke the
  connector's OAuth tokens or cancel work already started.

## Hub endpoints and request checks

- `GET /static/owner-consent` serves a non-personalized HTML page and loads
  `/static/owner-consent.js`. No inline script is required. Both paths are already
  covered by the deployed ingress allowlist.
- `GET <api_prefix>/me/owner-consent` requires the same-origin browser bearer. It
  returns the account, eligible connectors, the actor's grants and a five-minute
  CSRF token bound to that exact bearer and hub. It is not cacheable.
- `POST <api_prefix>/me/owner-consent` requires the hub's `Origin`, the current
  browser bearer and the token in `X-Owner-Consent-CSRF`. Send JSON
  `{ "action": "grant", "id": "<client_id>" }` or
  `{ "action": "revoke", "id": "<grant_id>" }`. Success is `204`.
  The writer transaction revalidates the session, active membership and action
  eligibility. A stale review requires reload and another confirmation; an expired
  or invalidated login requires sign-in. An authenticated removed member gets
  `403`; a bearer already invalidated by removal gets `401`.
