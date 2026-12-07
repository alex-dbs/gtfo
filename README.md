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

GTFO scans the decoded URL path. A path matches when it ends with `.env` or `.env.vault`, with case-sensitive matching. For example, `/prod.env` matches. The query string does not affect the match.

The defaults are a threshold of `5`, a window of `1h`, and a block duration of `24h`. Values must be positive. On the threshold request within the rolling window, GTFO returns HTTP 403 and does not call the next handler. The block then applies to every path from that IP until expiry. Blocked requests do not extend the block. Requests from other IPs are unaffected.

GTFO looks for the client IP in this order:

1. The single IP in the header named by `ipHeader`, if configured.
2. The leftmost address in `X-Forwarded-For`. For example, in `192.0.2.1, 192.0.2.2`, GTFO uses `192.0.2.1`. This also applies when `ipHeader` names `X-Forwarded-For`.
3. The connection IP from `RemoteAddr`, without its port.

A missing, blank, or invalid address falls through to the next source. Configure your edge proxy to overwrite client-supplied IP headers. Accept forwarded headers only from trusted proxies using Traefik's `forwardedHeaders.trustedIPs`. If clients can reach Traefik directly, do not use a custom header they can set themselves.

Only matching requests create or increase request history. State is in memory and shared by routers that use the same named middleware in one process. Different middleware names and different processes have separate state. A restart clears the state.

To add a scanned suffix, edit the `scanSuffixes` declaration in `rules.go`.
