# Multi-Project Auth Runtime

This fork can run Supabase Auth as a request-scoped multi-project service. When
`GOTRUE_MULTI_PROJECT_ENABLED=true`, the process no longer binds every request to
the top-level `GOTRUE_PROJECT_REF`, JWT secret, DB URL, site URL, OAuth config,
or SMTP config. Instead, an outer dispatcher resolves a `project_ref` from the
request and forwards the request to a cached per-project GoTrue runtime.

## Request Resolution

The dispatcher accepts three project lookup modes and rejects conflicting values:

1. Header: `GOTRUE_MULTI_PROJECT_PROJECT_REF_HEADER`, default
   `X-Supabase-Project-Ref`
2. Path prefix: `GOTRUE_MULTI_PROJECT_PATH_PREFIX`, default `/p/`
   - `/p/<project_ref>/token` is dispatched to project `<project_ref>` as
     `/token`
3. Host:
   - exact hosts from the project config
   - optional suffix from `GOTRUE_MULTI_PROJECT_HOST_SUFFIX`, for example
     `.supabase-api.verdent.ai`

`project_ref` values must match `^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`.

## Project Config Store

Projects are loaded from either:

- `GOTRUE_MULTI_PROJECT_CONFIG_FILE`
- `GOTRUE_MULTI_PROJECT_PROJECTS_JSON`
- derived shard configuration with `GOTRUE_MULTI_PROJECT_DERIVED_CONFIG_ENABLED=true`

The config can use an array or map form:

```json
{
  "projects": {
    "p_example": {
      "hosts": ["p_example.supabase-api.verdent.ai"],
      "config": {
        "api": {
          "external_url": "https://p_example.supabase-api.verdent.ai/auth/v1"
        },
        "db": {
          "driver": "postgres",
          "url": "postgres://supabase_auth_admin:secret@db.example/postgres",
          "namespace": "auth"
        },
        "jwt": {
          "secret": "project-specific-secret",
          "aud": "authenticated",
          "admin_roles": ["service_role", "supabase_admin"]
        },
        "site_url": "https://preview.example.com",
        "external": {
          "google": {
            "enabled": true,
            "client_id": ["google-client-id"],
            "secret": "google-secret",
            "redirect_uri": "https://p_example.supabase-api.verdent.ai/auth/v1/callback"
          }
        },
        "smtp": {
          "host": "smtp.example.com",
          "port": 587,
          "user": "smtp-user",
          "pass": "smtp-pass",
          "admin_email": "noreply@example.com"
        }
      }
    }
  }
}
```

Each project must provide at least:

- `config.api.external_url`
- `config.db.url`
- `config.jwt.secret` or `config.jwt.keys`
- `config.site_url`

For Supabase shard shared-runtime deployments, derived config avoids writing one
large JSON document for every project. Set:

```text
GOTRUE_MULTI_PROJECT_DERIVED_CONFIG_ENABLED=true
GOTRUE_MULTI_PROJECT_PUBLIC_API_BASE=https://supabase-api.verdent.ai
GOTRUE_MULTI_PROJECT_DB_HOST=<shard postgres or pgbouncer host>
GOTRUE_MULTI_PROJECT_DB_PORT=5432
GOTRUE_MULTI_PROJECT_DB_USER=<auth db user>
GOTRUE_MULTI_PROJECT_DB_PASSWORD=<auth db password>
GOTRUE_MULTI_PROJECT_DB_SSLMODE=require
GOTRUE_MULTI_PROJECT_JWT_MASTER_SECRET=<shared-runtime-jwt master>
```

The runtime derives:

```text
db.url     = postgres://<user>:<password>@<host>:<port>/tenant_<project_ref>?search_path=auth&sslmode=<mode>
jwt.secret = HMAC-SHA256(master, "supabase-shared-project-jwt:<project_ref>")
api.url    = <public_api_base>/p/<project_ref>/auth/v1
site_url   = <public_api_base>/p/<project_ref>
```

The project config is applied over the process-level config, then prepared with
the same defaults, validators, JWT key derivation, URL allow-list compilation,
SAML setup, and SMS template setup used by single-project GoTrue.

## Runtime Cache And Invalidation

Each resolved project gets a cached GoTrue child runtime and DB pool. The
project registry is refreshed after `GOTRUE_MULTI_PROJECT_CACHE_TTL`, default
`1m`. If the registry content changes, all cached child runtimes and DB pools
are closed and recreated on demand.

You can also enable an explicit reload endpoint:

- Set `GOTRUE_MULTI_PROJECT_RELOAD_SECRET`
- Optionally set `GOTRUE_MULTI_PROJECT_RELOAD_HEADER`, default
  `X-GoTrue-MultiProject-Reload-Secret`
- Call `POST /admin/projects/reload` with that header

If no reload secret is configured, the reload endpoint returns 404.

## Isolation Rules

- JWT signing and verification use the resolved project's JWT config.
- User/session queries use the resolved project's DB pool and auth schema.
- Magic links, OAuth state/callback URLs, SAML metadata, SMTP, SMS, and provider
  config use the resolved project's config.
- Admin APIs are project scoped in multi-project child runtimes. Admin tokens
  must use an admin role and include one of:
  - top-level `project_ref`
  - top-level `tenant_id`
  - `app_metadata.project_ref`
  - `app_metadata.tenant_id`
- Conflicting project values across header/path/host are rejected before
  reaching GoTrue handlers.

## Operational Notes

The dispatcher is intentionally additive. Single-project mode still uses the
existing startup path: `LoadGlobal -> storage.Dial -> NewAPI`.

For BaaS integration, the project config store should be generated from the
binding registry (`preview_host -> project_ref -> Supabase runtime config`).
When a binding changes, update the config source and call the reload endpoint.
