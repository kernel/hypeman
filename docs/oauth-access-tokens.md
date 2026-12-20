# OAuth access tokens

Hypeman can accept access tokens issued by an OAuth authorization server, either beside tokens
signed with `jwt_secret` or without `jwt_secret` at all. For these tokens the server is a resource
server: it holds the authorization server's public keys, so it can verify the tokens and cannot issue
them. `hypeman-auth` is such an authorization server; see
[Authorization server](authorization-server.md).

## Configure

```yaml
oauth:
  audiences:
    - https://hypeman.example.com
  authorization_servers:
    - issuer: https://auth.example.com
```

| Key | Meaning |
|---|---|
| `audiences` | The names this server answers to. A token is accepted only if its `aud` holds at least one of them. Servers that share an audience accept the same tokens. |
| `authorization_servers[].issuer` | The authorization server's issuer URL. It must equal a token's `iss` exactly. |
| `authorization_servers[].jwks` | Where the server's public keys come from; see [Keys](#keys). Optional. |

Restart after a change. A block that is not valid stops the server from starting, and so does a
key it does not know.

## Authentication modes

Hypeman selects its authentication mode from `jwt_secret` and `oauth`:

| Mode | Configuration | Accepted API credentials |
|---|---|---|
| `secret_only` | `jwt_secret` set, no `oauth` block | Tokens signed with `jwt_secret` (and `jwt_verification_secrets` during rotation). Default for standalone installs. |
| `oauth_and_secret` | Both `jwt_secret` and a valid `oauth` block | Authorization-server access tokens and secret-signed tokens. Use this mode while migrating callers. |
| `oauth_only` | Valid `oauth` block, no `jwt_secret` and no `jwt_verification_secrets` | Authorization-server access tokens only. Zero HMAC keys are loaded; every non-access token is rejected on API, streaming/upgrade (`exec`, `cp`, `logs`), registry (`/v2`, `/v2/token`), and peer mTLS standby export routes. Process-local builder registry grants keep working. |

Startup validation enforces the mode strictly:

- `oauth` is validated first; partial or invalid OAuth configuration is always fatal, with or without `jwt_secret`.
- Without `oauth`, a missing, empty, whitespace-only, or placeholder `jwt_secret` is fatal.
- With `oauth` configured, a placeholder or whitespace-only `jwt_secret` is still fatal, and setting `jwt_verification_secrets` without a primary `jwt_secret` is fatal.
- Environment overrides (`JWT_SECRET`, `JWT_VERIFICATION_SECRETS`, `OAUTH__*`) are applied before mode selection; `JWT_VERIFICATION_SECRETS='[]'` clears a YAML `jwt_verification_secrets` list, while an unset or empty `JWT_SECRET` preserves the YAML value.

## Move a host from `jwt_secret` to OAuth-only

1. **Configure OAuth alongside `jwt_secret` (`oauth_and_secret`).** Add the `oauth` block and restart. Confirm access tokens work and `hypeman_auth_mode{mode="oauth_and_secret"}` is `1`.
2. **Move callers to access tokens.** Migrate every API, registry, and standby-transfer caller to authorization-server access tokens. Watch `hypeman_secret_token_requests_total` (and optionally enable `jwt_caller_details: true`, see [JWT secret rotation](jwt-rotation.md#monitor)) reach zero before removing the secret.
3. **Remove the secret and restart (`oauth_only`).** Remove or empty `jwt_secret` and `jwt_verification_secrets` in the config file, and ensure `JWT_SECRET` and `JWT_VERIFICATION_SECRETS` are not supplying secrets from the environment. Restart Hypeman.
4. **Verify.** Confirm the startup log reports `API authentication mode configured` with `mode=oauth_only` and `hmac_keys=0`, and that `hypeman_auth_mode{mode="oauth_only"}` is `1`. In `oauth_only` mode, `hypeman_secret_token_requests_total` is not registered, so its series disappears rather than reading zero; use `hypeman_auth_mode` to track host state after the switch.

### What stops working without `jwt_secret`

- Locally signed HMAC tokens (API bearer tokens, registry user tokens, and secret-signed registry tokens such as those minted by `import-tart --mint-token`).
- `hypeman-token` (`cmd/gen-jwt`), which exits with an error when `jwt_secret` is absent.
- Source builds continue working because builder VMs authenticate to the embedded registry with process-local in-memory grants rather than `jwt_secret`.

### Roll back

To accept secret-signed tokens again, restore `jwt_secret` (and `jwt_verification_secrets` if needed) in the config file or via `JWT_SECRET`, then restart Hypeman. The server returns to `oauth_and_secret` mode immediately.

## What a token needs

Access tokens follow the JWT format of [RFC 9068](https://www.rfc-editor.org/rfc/rfc9068).

| Part | Requirement |
|---|---|
| `typ` header | `at+jwt`. A token without it is never checked against an authorization server's keys, and a token with it is never checked against `jwt_secret`. |
| `alg` header | An asymmetric algorithm: RS256, RS384, RS512, PS256, PS384, PS512, ES256, ES384, ES512 or EdDSA. The key must be of that algorithm's kind, and for ES256, ES384 and ES512 on its curve. |
| `kid` header | Names the signing key. It may be left out only when the server publishes a single key. |
| `iss` | A configured `issuer`. |
| `aud` | A string or a list holding at least one configured audience. |
| `sub` | Who the token is for. It is the user in logs. |
| `client_id` | The client the token was issued to. Required. |
| `iat`, `exp` | Required. `nbf` is honoured if present. Clocks may differ by 30 seconds. |
| `scope` | Optional. Space-separated permissions such as `instance:read image:read`, or `*` for all of them. |
| `jti` | The token's ID. Required. |

A token is at most 16 KB. Its lifetime is the authorization server's to choose. An access token
can be used more than once, even when the identity token exchanged for it was single-use.
With `hypeman-auth`, a [rule](authorization-server.md#issuers-and-rules) can explicitly let the
access token outlive that identity token for up to 900 seconds from issuance. Hypeman checks the
access token's own `exp` with 30 seconds of leeway; it does not check the original identity token.

A token without a `scope` has no permissions. This differs from a token signed with `jwt_secret`,
where a missing `permissions` claim means full access. The registry under `/v2` checks an access
token's permissions too: `image:read` to pull, `image:read` and `image:write` to push, and
`image:delete` for a DELETE request. A token signed with `jwt_secret` can do all of it whatever
its permissions.

`revoked_token_hashes` applies to access tokens as it does to the others. Revoking a token signed
with ES256, ES384 or ES512 also revokes the second token string that carries the same signature.

## Keys

`jwks.type` selects the source:

| Type | Source |
|---|---|
| `discovery` (default) | The key set named by `jwks_uri` in the server's [RFC 8414](https://www.rfc-editor.org/rfc/rfc8414) metadata, at `/.well-known/oauth-authorization-server`. |
| `explicit_url` | The key set at `jwks.url`. |
| `inline` | The public JWKs listed in `jwks.keys`. Nothing is fetched. |

`jwks.ca_cert_pem` replaces the system roots for the fetch.

During [normal key rotation](authorization-server.md#rotate-the-signing-key), make the new public
key available before it signs and keep the old one available until its last tokens expire, including
the 30 seconds of leeway. For `inline`, update the key list and restart at each change.

Fetched keys are handled so that requests do not wait on the authorization server:

- Keys are fetched over HTTPS from public addresses only, without redirects or a proxy, and kept
  for five minutes. After that they are refreshed in the background while requests are still
  verified with the last key set.
- A token signed with a key the last set lacks triggers a refresh, at most one a minute. This is
  how a new signing key is picked up without a restart.
- The last key set is also saved under `<data_dir>/oauth/keys/`, with the time it was fetched. A
  server that restarts continues from that copy as if it had kept running: a copy fetched less
  than five minutes ago is used until those five minutes are over, and an older one is used while
  the key set is fetched again. Only a server with no saved copy, such as one that has just been
  configured, makes its first requests wait for a fetch.
- If a fetched key set cannot be saved, the older copy is removed, so that a restart cannot bring
  back keys the authorization server has withdrawn since. The restart then waits for a fetch.

A key removed from the authorization server stops being trusted at the next successful fetch, at
most five minutes later while the authorization server is reachable, whether or not the server
restarted in between. A key set that is empty, or holds only valid public keys for other purposes
such as encryption, is such a fetch too, and withdraws every key. While the authorization server
is unreachable or answers with anything else, the last key set stays trusted, for as long as that
lasts. To drop it at once, delete the saved copy and restart: until a fetch succeeds, no access
token is then accepted.

## Monitor

`hypeman_auth_mode{mode="secret_only"|"oauth_and_secret"|"oauth_only"}` is a gauge set to `1` for
the server's active authentication mode, reflecting the configuration and environment overrides
loaded at startup. Alert on `hypeman_auth_mode{mode!="oauth_only"} == 1` to detect hosts that still
hold an HMAC secret. The same mode is logged once at startup (`API authentication mode configured`,
with `mode`, `hmac_keys`, and `authorization_servers`).

`hypeman_jwt_validations_total{key_role="authorization_server"}` counts verified access tokens.

A key fetch that fails is logged as a warning, with whether the last key set is still in use, at
most every ten seconds for each authorization server. A copy that could not be saved is logged as a
warning as well, or as an error if the older copy could not be removed either. A start from the
saved copy is logged at info level, with the copy's fetch time.
