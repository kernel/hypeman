# JWT secret rotation

`jwt_secret` signs tokens; it and `jwt_verification_secrets` verify them.
Generate a new secret with `openssl rand -hex 32` and store it securely.

## Rotate

Apply each phase with a restart:

| Phase | `jwt_secret` | `jwt_verification_secrets` | Action |
|---|---|---|---|
| Accept both | `<old>` | `["<new>"]` | Deploy everywhere; verify both keys on API and registry, including `/v2/token`. |
| Switch signing | `<new>` | `["<old>"]` | Reissue API/CLI tokens with the same identity and permissions; update every caller. New builder tokens use the new key. |
| Retire old | `<new>` | `[]` | After all callers migrate and old-key builds finish or tokens expire, remove the old key. Verify old tokens fail and new tokens work. |

`/v2/token` does not re-sign credentials. Account for infrequent callers and
year-long installer-issued CLI tokens.

## Caveats

- **Environment overrides YAML:** `JWT_SECRET` sets the signing key;
  `JWT_VERIFICATION_SECRETS='["<old>"]'` sets verification keys as a JSON array.
  Use `'[]'` to clear them; an unset or empty value preserves the YAML list.
- **Restarts can interrupt connections.** Check service process-kill settings
  and `caddy.stop_on_shutdown` (default: `true`).
- **Compromised key:** minimize overlap. Anyone holding an accepted key can
  forge tokens until it is removed.

## Monitor

`hypeman_jwt_validations_total{key_role="fallback"}` shows old-key validations
after switching signing. It is not an authorized-request count; zero activity
does not prove every caller migrated.

To find the callers that still present secret-signed tokens, for example before
moving them to access tokens, use
`hypeman_secret_token_requests_total{kind, source, subject}`. It counts each
request authenticated with a token signed with `jwt_secret` or a
`jwt_verification_secrets` key once, whichever key verified it; access tokens
are not counted.

- `kind`: `api` for API routes, `registry` for the registry or `/v2/token` with
  a user token, `builder` for a registry-scoped (build) token.
- `source`: where the request came from. `loopback`, `host` (one of this
  host's interface addresses, or an address `api.hostname` resolves to),
  `guest` (`network.subnet_cidr`, or `network.macos_subnet_cidr` on macOS),
  `remote` (anything else) or `unknown`. It is judged by the TCP peer, not by
  `X-Real-IP` or `True-Client-IP`. A connection from loopback that carries
  `X-Forwarded-For`, such as one from the API ingress proxy, is judged by that
  header's rightmost address, so a local process can claim any source.
- `subject`: the token's `sub`. Build tokens share `builder-*`, a token without
  one is `none`, and a subject over 64 characters or with spaces or non-ASCII
  characters is `other`. Only the first 16 other subjects a process sees get
  their own value; later ones are `other` until it restarts.

A process has at most 3 × 5 × 19 = 285 series of it.

The same requests are logged as `secret-signed token accepted` at info level,
sampled, with the full subject (up to 128 characters), `kind`, `source`,
`has_permissions` (for `api` and `registry`, false means full access), `client_ip`,
`method` and `path`. Each combination of kind, source, subject and
`has_permissions` is logged the first time it is seen, then at most once every
10 minutes with `suppressed_since_last`, the requests not logged since. A
process tracks up to 1024 combinations; while all are in use and none is older
than 10 minutes, a new combination is counted but not logged. The token itself
is never logged.
