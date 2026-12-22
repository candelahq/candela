# Generic OIDC Authentication

Candela supports any OIDC-compliant identity provider through config-driven
resolver chains. This replaces the need for Firebase Auth as the sole identity
backend, enabling enterprises using Zitadel, Auth0, Okta, Keycloak, or Cognito
to adopt Candela without changing their existing identity infrastructure.

## Quick Start

Add your OIDC provider to `config.yaml`:

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-idp.example.com
      audience: candela-server
```

That's it. Candela auto-discovers the JWKS endpoint from your issuer's
`.well-known/openid-configuration` and validates tokens at request time.

## How It Works

1. Client sends `Authorization: Bearer <id_token>` with a token from your OIDC provider
2. Candela's resolver chain tries each configured resolver in order
3. The OIDC resolver verifies the token signature via JWKS, checks audience and expiry
4. On success, the `sub` and `email` claims become the user's identity
5. Normal budget enforcement, RBAC, and tenant validation apply

## Provider-Specific Configs

### Zitadel

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-instance.zitadel.cloud
      audience: your-project-id
      claim_mapping:
        tenants: "urn:zitadel:iam:org:project:roles"
```

### Auth0

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-tenant.auth0.com
      audience: https://candela-api
```

### Okta

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-org.okta.com/oauth2/default
      audience: candela
```

### Keycloak

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://keycloak.example.com/realms/your-realm
      audience: candela-server
```

### AWS Cognito

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://cognito-idp.us-east-1.amazonaws.com/us-east-1_XXXXXXXXX
      audience: your-cognito-client-id
```

## Migration from Firebase

Add the OIDC resolver **before** Firebase to prioritize new tokens while
maintaining backward compatibility for existing Firebase sessions:

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-idp.example.com
      audience: candela-server
    - type: firebase        # fallback for existing browser sessions
    - type: google_oauth    # fallback for CLI users (candela auth login)
```

The resolver chain tries each resolver in order. The first resolver that
recognizes the token wins. Unrecognized tokens fall through to the next resolver.

## Claim Mapping

By default, Candela maps these standard OIDC claims:

| Claim | Default | Maps to |
|:---|:---|:---|
| `sub` | Subject | `Identity.ID` |
| `email` | Email | `Identity.Email` |
| `roles` | Roles | (future: RBAC) |
| `candela.tenants` | Tenant IDs | `Identity.TenantIDs` |

Override any claim name with `claim_mapping`:

```yaml
auth:
  resolvers:
    - type: oidc
      issuer: https://your-idp.example.com
      audience: candela-server
      claim_mapping:
        subject: "sub"
        email: "email"
        roles: "custom:roles"
        tenants: "custom:tenant_ids"
```

Most providers use standard claims — you only need `claim_mapping` if your
provider uses custom claim names for tenant or role information.

## Resolver Types

| Type | Description | When to Use |
|:---|:---|:---|
| `oidc` | Generic OIDC with auto-discovery | Any OIDC provider |
| `firebase` | Firebase Auth ID tokens | Browser UI with Firebase Auth SDK |
| `google_oidc` | Google ID tokens (Cloud Run) | `candela-local` behind Cloud Run |
| `google_oauth` | Google OAuth2 access tokens | `candela auth login --provider gcp` |

## Tenant Validation (Planned)

> **Note**: The `TenantValidator` infrastructure exists internally but is not yet
> exposed as a config option. When wired, you'll be able to switch to `verified`
> tenant mode so that `X-Candela-Tenant-Id` headers are validated against signed
> JWT claims.

For now, configure `claim_mapping.tenants` to extract tenant IDs from your OIDC
tokens. The tenant IDs are populated on `Identity.TenantIDs` and available for
application-level validation.

## CLI Authentication

Candela's local CLI proxy (`candela`) supports two IdP-native authentication flows alongside legacy GCP/IAP credentials:

### 1. BFF-Minted Revocable CLI Tokens (Recommended for BFF deployments)

When the server enables BFF OIDC authentication with PostgreSQL (`CANDELA_BFF_ENABLED=true`), developers need **zero OIDC client configuration** on their laptops:

```yaml
# ~/.config/candela/config.yaml
remote: https://candela.example.com
```

```bash
candela auth login                 # opens <remote>/auth/cli-login (completes SSO if needed)
candela auth status                # shows stored token prefix and expiry
candela auth token                 # prints bearer token for piping
candela auth logout                # revokes token server-side and deletes local entry
```

Tokens use the `cnd_cli_` prefix, are stored SHA-256 hashed in PostgreSQL (`cli_tokens`), default to a 30-day TTL (`CANDELA_CLI_TOKEN_TTL_DAYS`, clamped `1..90`), bypass resolver caches for **instant revocation** (`DELETE /api/v1/cli-tokens/{id}` or user deactivation), and are also manageable via `GET/POST /api/v1/cli-tokens`.

### 2. Generic OIDC PKCE (`--provider oidc`)

For headless/non-BFF deployments or environments requiring short-lived IdP JWTs directly:

```yaml
# ~/.config/candela/config.yaml
remote: https://candela.example.com
auth_mode: oidc                    # optional: auto-selected when oidc.* is set and no CLI token exists
oidc:
  issuer: https://your-idp.example.com
  client_id: candela-cli           # public RFC 8252 native client with PKCE + refresh token grant
  token_type: auto                 # auto (default), id_token, or access_token
  scopes: [openid, email, profile, offline_access]
```

```bash
candela auth login --provider oidc
candela auth status --provider oidc
candela auth token --provider oidc
candela auth logout --provider oidc
```

With `token_type: auto`, Candela sends the `access_token` when it is a JWT carrying a non-empty `email` claim, and automatically falls back to `id_token` otherwise (for IdPs like Zitadel where `email` is omitted from access tokens by default). Tokens refresh automatically via `refresh_token` before expiry.

## Backward Compatibility

If `auth.resolvers` is not set in your config, Candela uses the legacy
Firebase-based chain (Firebase → Google OIDC → Google OAuth). **Existing
deployments require zero config changes.**
