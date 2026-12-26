# Security policy

## Supported versions

Security fixes target the latest release (0.23.x) and main in the upstream repository. Review deployment changes before updating.

## Reporting a vulnerability

Use GitHub private vulnerability reporting: [report a vulnerability](https://github.com/Victoroide/quarry-rag/security/advisories/new). If the form is unavailable, use the contact details on Victoroide's GitHub profile to arrange a private report. Do not disclose an exploit in an issue, pull request or public discussion.

Include the affected commit or image tag, expected and actual behavior, a minimal reproduction, impact and any suggested mitigation. Use synthetic documents and redact service tokens, credentials, signed download links and sensitive data. Do not test against deployments or documents you do not own.

## Response timeline

Victoroide aims to acknowledge reports within three business days and provide an initial assessment within seven business days. Confirmed reports receive a fix plan or status update within 30 days. Fix timing depends on impact and deployment constraints; urgent issues may receive a mitigation before a release. Coordinate disclosure after a fix or mitigation is available.

## Scope and deployment boundaries

- Service and grants authentication: every data route requires `X-Service-Token` in deployed modes. In `AUTHZ_MODE=service`, callers must send accurate `allowed_document_ids` for restricted queries. In `AUTHZ_MODE=grants`, every data route also requires a verified short-lived JWT bearer token, enforces tenant/grant isolation server-side, redacts document/object/subject identifiers from telemetry, and records a restricted security audit trail (`grant_catalog_security_audit`). Keep service and subject credentials secret and rotate keys with overlap (see [API authentication](docs/api.md#authentication)).
- Public probes and metrics: `/health`, `/livez` and `/readyz` are public and require no authentication. When `METRICS_ADDR` is set, `GET /metrics` runs unauthenticated on a separate listener; restrict direct network access (see [deployment metrics](docs/deployment.md#metrics)).
- MCP over HTTP: off by default. `MCP_HTTP_ENABLED=true` opens a separate listener on `127.0.0.1:8082`, where every request for a tool needs the credentials of the API. With `MCP_HTTP_OAUTH_DISCOVERY=true` it also shows its own address and that of the token issuer to callers without credentials. The service has no TLS, so connections from other machines need a proxy with TLS (see [HTTP endpoint](docs/mcp.md#http-endpoint)).
- S3 presigned downloads: a signed link grants temporary file access to anyone holding it. Avoid logging or sharing links and restrict storage permissions.
- Uploaded file parsing: malformed documents, parser resource exhaustion and request size bypasses are in scope. Use a small synthetic file when reporting.
- Retrieved text: excerpts are delimited with per-request markers and stripped of invisible characters before synthesis. Hostile text in a caller's own documents can still influence answers. Reports about unauthorized document access, data disclosure or unsafe handling of retrieved content are in scope.

Offline mode is for local development only. It is not an authentication bypass that is safe to enable in a deployed service.
