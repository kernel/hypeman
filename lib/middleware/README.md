# middleware

HTTP middleware for the hypeman API.

## Authentication

JWT bearer token validation for protected endpoints. Extracts user identity and adds it to the request context.

A token is either signed with `jwt_secret` or, when `oauth.authorization_servers` is configured, an access token one of those servers issued; see [docs/oauth-access-tokens.md](../../docs/oauth-access-tokens.md). When `oauth` is configured and `jwt_secret` is omitted (`oauth_only` mode), only authorization-server access tokens are accepted (and process-local registry grants on `/v2`). An access token's `scope` is read as the permissions list.

Tokens whose SHA-256 appears in `revoked_token_hashes` are rejected even when they are correctly signed and unexpired, so a single leaked token can be revoked without rotating `jwt_secret`. Revoked tokens are logged at warn level with the request path and remote address.

A request whose client went away before its credentials could be checked is answered `499`, not `401`: either the token's verification was canceled, or the body the request validator reads first could not be read. The access log then shows a refused credential only when one was refused.

## Resource Resolution

Automatically resolves user-provided identifiers (IDs, names, or prefixes) to full resource objects before handlers run. This enables:

- **Flexible lookups**: Users can reference resources by full ID, name, or ID prefix
- **Consistent error handling**: Returns 404 for not-found, handles ambiguous matches
- **Automatic logging enrichment**: The resolved resource ID is added to the request logger

Handlers can trust that if they're called, the resource exists and is available via `mw.GetResolvedInstance[T](ctx)` etc.

## Observability

OpenTelemetry instrumentation for HTTP requests, including request counts, latencies, and status codes.
