# gtfo

GTFO is a Traefik middleware that blocks an IP address after repeated scan requests.

## Install from a local checkout

Place this checkout at `plugins-local/src/github.com/alex-dbs/gtfo` under Traefik's working directory. For the official Docker image, mount it at `/plugins-local/src/github.com/alex-dbs/gtfo`.

Declare the plugin in Traefik's static configuration:

```yaml
experimental:
  localPlugins:
    gtfo:
      moduleName: github.com/alex-dbs/gtfo
```

Restart Traefik to load the plugin.

## Configure and attach the middleware

Add a middleware and attach its name to an existing router in the dynamic configuration. The example uses the file provider:

```yaml
http:
  middlewares:
    gtfo:
      plugin:
        gtfo:
          threshold: 5
          window: 1h
          blockDuration: 24h
          ipHeader: ""  # Optional. For example: X-Real-IP
  routers:
    app:
      # Keep the existing router rule and service.
      rule: Host(`example.com`)
      service: app
      middlewares:
        - gtfo
```

Use the name under `http.middlewares` in each router's `middlewares` list. Keep the existing router's rule and service when you add this middleware. Set the static and dynamic YAML in the configuration used by your Traefik instance.

## Matching and state

By default, GTFO counts requests whose decoded URL path matches a built-in rule. The rules are case-sensitive and ignore the query string. A match only increments the request counter. It does not prove intent, and GTFO does not block public templates or ordinary configuration files by default.

The built-in IDs are:

- `.env` matches paths ending in `.env`, plus dotfiles with a recognized `.env` profile or backup suffix at any directory depth. For example, `/app/.env.production`, `/app/.env.local.bak`, and `/.env.php.bak` match. `/app/.env.php`, `/app/.env.example`, and `/assets/.env.js` do not.
- `.env.vault` matches paths ending in `.env.vault`, but not `.ENV.VAULT`.
- `git-metadata` matches selected paths under `/.git/`, such as `/.git/HEAD`. It does not match `/.git/config/extra`.
- `credential-files` matches selected credential files at the root, such as `/.aws/credentials`, and their backups. It does not match public SSH keys.
- `config-backup` matches backups of `/web.config`, such as `/web.config.bak`. The live `/web.config` file, `/wp-config.php`, and `/wp-config.php.bak` do not match.

To count requests for numbered exports and turn off the `.env` rule, add these fields under `http.middlewares.gtfo.plugin.gtfo`:

```yaml
rules:
  - '^/exports/[0-9]+(/|$)'
disabledBuiltins: [".env"]
```

Each entry in `rules` is a [Go regular expression](https://pkg.go.dev/regexp/syntax). A pattern can match anywhere in the decoded path. Use `^` for the start and `$` for the end. The example matches `/exports/42/file.csv` but not `/exports/draft/file.csv`. GTFO rejects blank or invalid patterns when Traefik loads the middleware.

`disabledBuiltins` accepts any built-in ID listed above. The other built-in rules stay active in this example. List all built-in IDs to use only your own rules. A custom rule can still match a path after you disable a built-in. A request counts once even if several rules match.

The defaults are a threshold of `5`, a window of `1h`, and a block duration of `24h`. Values must be positive. On the threshold request within the rolling window, GTFO returns HTTP 403 and does not call the next handler. The block then applies to every path from that IP until expiry. Blocked requests do not extend the block. Requests from other IPs are unaffected.

GTFO looks for the client IP in this order:

1. The single IP in the header named by `ipHeader`, if configured.
2. The leftmost address in `X-Forwarded-For`. For example, in `192.0.2.1, 192.0.2.2`, GTFO uses `192.0.2.1`. This also applies when `ipHeader` names `X-Forwarded-For`.
3. The connection IP from `RemoteAddr`, without its port.

A missing, blank, or invalid address falls through to the next source. Configure your edge proxy to overwrite client-supplied IP headers. Accept forwarded headers only from trusted proxies using Traefik's `forwardedHeaders.trustedIPs`. If clients can reach Traefik directly, do not use a custom header they can set themselves.

Only matching requests create or increase request history. State is in memory and shared by routers that use the same named middleware in one process. Different middleware names and different processes have separate state. A restart clears the state.
