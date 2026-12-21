# gtfo

GTFO is a Traefik middleware that blocks a client IP after repeated scan requests for sensitive paths. Scanners look for files such as `.env`, git metadata, and private keys, which are easily identifiable.

## Install

Install GTFO from the [Traefik Plugin Catalog](https://plugins.traefik.io/plugins). Add this block to Traefik's static configuration. Set `version` to the release that the catalog lists for GTFO:

```yaml
experimental:
  plugins:
    gtfo:
      moduleName: github.com/alex-dbs/gtfo
      version: v0.2.1
```

Restart Traefik to download and load the plugin. You do not need to copy or mount the source.

## Configure

Add the middleware to the dynamic configuration, then attach its name to a router. This example uses the file provider:

```yaml
http:
  middlewares:
    gtfo:
      plugin:
        gtfo:
          threshold: 5
          window: 1h
          blockDuration: 24h
  routers:
    app:
      rule: Host(`example.com`)
      service: app
      middlewares:
        - gtfo
```


### Redis storage

To share scan history and blocks across Traefik replicas, set `storage` to `REDIS` and add a Redis URL:

```yaml
http:
  middlewares:
    gtfo:
      plugin:
        gtfo:
          storage: REDIS
          redis:
            url: redis://redis:6379/0
            timeout: 1s
            keyPrefix: traefik:gtfo
```

`redis.url` is required for Redis storage. Use `rediss://` for TLS. You can put credentials in the URL and the database number in its path. Do not add a query or fragment. `timeout` defaults to `1s`, and `keyPrefix` defaults to `traefik:gtfo`.

If GTFO cannot complete a Redis storage operation, it uses memory and retries the connection every minute. Once Redis responds to `PING`, GTFO switches back and discards the scan history and blocks held in memory.

| Option             | Default | Meaning                                                        |
| ------------------ | ------- | -------------------------------------------------------------- |
| `threshold`        | `5`     | Number of matching requests from one IP before GTFO blocks it. |
| `window`           | `1h`    | Time span in which GTFO counts matching requests.              |
| `blockDuration`    | `24h`   | How long a block lasts.                                        |
| `statusCode`       | `403`   | HTTP status code that GTFO returns for blocked requests.       |
| `ipHeader`         | none    | Header that carries the client IP, for example `X-Real-IP` or `CF-Connecting-IP`     |
| `ignoredIPs`       | none    | Client IPs that GTFO never checks.                             |
| `ignoredCIDRs`     | none    | Client CIDR ranges that GTFO never checks.                     |
| `storage`          | `MEMORY` | Storage backend for scan history and blocks. Set to `REDIS` to use Redis. |
| `redis`            | none    | Redis connection settings. Required when `storage` is `REDIS`. |
| `rules`            | none    | Extra patterns for scan paths.                                 |
| `disabledBuiltins` | none    | Built-in rules to disable.                                     |


`threshold` must be at least 1. `window` and `blockDuration` must be positive durations, such as `90s` or `24h`. `statusCode` must be a client or server error status between 400 and 599. Traefik rejects the middleware at load time when a value is invalid.

### Docker labels & cli

When Traefik runs in Docker with the Docker provider, you can keep the plugin install in the static configuration and move the middleware to labels:

```yaml
services:
  traefik:
    image: traefik:v3.7
    command:
      - --providers.docker
      - --experimental.plugins.gtfo.modulename=github.com/alex-dbs/gtfo
      - --experimental.plugins.gtfo.version=v0.2.1
  app:
    labels:
      - traefik.http.routers.app.rule=Host(`example.com`)
      - traefik.http.middlewares.gtfo.plugin.gtfo.threshold=5
      - traefik.http.middlewares.gtfo.plugin.gtfo.window=1h
      - traefik.http.middlewares.gtfo.plugin.gtfo.blockDuration=24h
      - traefik.http.routers.app.middlewares=gtfo
```

For list options, put a comma-separated value in the label, for example `traefik.http.middlewares.gtfo.plugin.gtfo.disabledBuiltins=.env,config-backup` or `traefik.http.middlewares.gtfo.plugin.gtfo.ignoredCIDRs=10.0.0.0/8,192.168.0.0/16`. A regular expression that contains a comma cannot be set from a label, so use the file provider for that pattern.

## What counts as a scan (builtin rules)

GTFO matches the decoded URL path without the query string. Matching is case-sensitive. A request counts once, even when several rules match. A match does not prove intent.

Built-in rules match complete path suffixes at any depth. For example, `/.bashrc` also matches `/home/user/.bashrc`. Partial filenames and extra trailing path components do not match.

The built-in rules are:

- `.env` matches paths that end in `.env`, `.env.config`, `.flaskenv`, `.env.json`, `.env.yml`, or `.env.yaml`, and dotfiles with a known `.env` profile or backup suffix at any depth. For example, `/app/.env.production`, `/gemini.env`, `/smtp.env`, `/aws.env.json`, and `/.env.php.bak` match. `/app/.env.php`, `/app/.env.example`, and `/assets/.env.js` do not.
- `.env.vault` matches paths that end in `.env.vault`. It does not match `.ENV.VAULT`.
- `git-metadata` matches selected `/.git/` path suffixes, such as `/.git/HEAD`. It does not match `/.git/config/extra`.
- `credential-files` matches `/.aws/credentials`, `/.aws/cli/cache`, `/.ssh/id_*` private keys, `/.git-credentials`, `/.gitconfig`, `/.netrc`, `/.pgpass`, `/.htpasswd`, and `/.s3cfg`, plus their backups. It does not match public keys such as `/.ssh/id_rsa.pub`.
- `config-backup` matches backups of `/web.config`, such as `/web.config.bak`. For example, `/app/web.config.bak` matches; the live `/web.config`, `/wp-config.php`, and `/wp-config.php.bak` do not.
- `shell-files` matches paths ending in `/.bash_history`, `/.bashrc`, `/.profile`, `/.zsh_history`, or `/.zshrc`. For example, `/home/user/.bash_history` matches, but `/home/user/.bash_history.old` and `/home/user/.bash_history/extra` do not. It does not match `/.bash_profile`.
- `php-backups` matches backups of `/index.php`, `/database.php`, `/settings.php`, `/configuration.php`, and `/config.inc.php` with a suffix such as `.bak`, `.old`, `.save`, or `.txt`. For example, `/app/index.php.bak` and `/config.inc.php.bak` match. The live `/index.php` does not.
- `cloud-credentials` matches paths ending in `credentials.json`, `credentials.yml`, or `credentials.yaml`. Prefixes can contain lowercase letters, digits, hyphens, and underscores. The same extensions apply to `secrets`, `serviceAccountKey`, `service-account`, `firebase-adminsdk`, `firebase-key`, `google-services`, `google-key`, `gcp-sa`, `gcp-key`, `apikeys`, and `sa`. It also matches `/bedrock/credentials`, `/bedrock-credentials`, and `/secrets.txt`.
- `cloud-config` matches `/.aws/config`, `/s3.key`, and `/s3.secret`. It also matches `.azure-pipelines`, `aws-bedrock`, `amplify`, `serverless`, and `sam-template` with `.yml` or `.yaml`, and `.json`, `.yml`, or `.yaml` for `aws`, `azure`, `vertex`, `vertex-ai`, `google-ai`, `azure-openai`, `sendgrid`, `hubspot`, and `vercel`. For example, `/app/aws.json` matches, but `/aws.json.bak` does not.
- `agent-config` matches paths ending in `/.claude/settings`, `/.mcp`, `/mcp`, or `/opencode` with a `.json`, `.yml`, or `.yaml` extension. It does not match `/mcp_servers.json`.
- `terraform` matches paths ending in `/terraform.tfstate`, `/terraform.tfvars`, or `/secrets.tfvars`, plus backups such as `/terraform.tfstate.backup`.
- `spring-actuator` matches paths ending in `/actuator/env`, `/actuator/configprops`, `/actuator/mappings`, or `/actuator/heapdump`. It does not match `/actuator/health`.
- `svn-metadata` matches paths ending in `/.svn/entries`.

To add your own patterns, list them under `rules`:

```yaml
rules:
  - '^/exports/[0-9]+(/|$)'
```

Each entry is a [Go regular expression](https://pkg.go.dev/regexp/syntax) that can match anywhere in the path. Use `^` for the start and `$` for the end. This example matches `/exports/42/file.csv` but not `/exports/draft/file.csv`. GTFO rejects blank or invalid patterns at load time.

To disable a built-in rule, list its ID under `disabledBuiltins`:

```yaml
disabledBuiltins: [".env"]
```

Disabling one rule leaves the others active. A custom rule can still match a path after you disable a built-in rule. List every built-in ID to use only your rules.

## Performance

GTFO checks the path of every request.

These times come from Go benchmarks on an Apple M4 Pro with Go 1.27.3:

| Path | Time per check |
| ---- | -------------- |
| `/health` | 4 ns |
| `/api/users/42` | 8 ns |
| `/home/alice/projects/app/.bash_history` | 11 ns |
| `/assets/app.js` | 20 ns |
| `/api/secrets.json` | 26 ns |

Each check allocates no memory. Run `go test -run '^$' -bench BenchmarkRuleEvaluation` to repeat the measurement.

## Ignoring clients

Set `ignoredIPs` to single addresses and `ignoredCIDRs` to ranges. GTFO passes requests from these clients to the next handler without blocking them.

```yaml
ignoredIPs:
  - 192.0.2.10
  - 2001:db8::1
ignoredCIDRs:
  - 10.0.0.0/8
  - 2001:db8:100::/48
```

GTFO finds the client IP as described in [Blocking](#blocking).

An `ignoredIPs` entry keeps its IPv6 zone. The entry `fe80::1%en0` matches only that address and zone. The same address with another zone, or with no zone, is still checked. A CIDR range has no zone. GTFO matches `ignoredCIDRs` entries against the client address without its zone. A client from `2001:db8:100::1%en0` matches `2001:db8:100::/48`.

Use `/96` or longer for an IPv4-mapped IPv6 range in `ignoredCIDRs`. For example, `::ffff:192.0.2.0/120` is valid. GTFO logs a warning and skips a mapped range that is shorter than `/96`. The middleware still loads, and the other entries still apply. GTFO rejects other invalid addresses and ranges at load time.

## Blocking

When matching requests from one IP reach the threshold, GTFO returns the configured `statusCode`, HTTP 403 by default, for that request and does not call the next handler. The body is the status text, such as `Forbidden`. The block applies to every path from that IP until it expires. A request during the block does not extend it. Other IPs are unaffected.

GTFO finds the client IP in this order:

1. The IP in the header named by `ipHeader`, if you set it.
2. The leftmost address in `X-Forwarded-For`, for example `192.0.2.1` in `192.0.2.1, 192.0.2.2`.
3. The connection IP from `RemoteAddr`, without the port.

A missing, blank, or invalid address falls through to the next source. Set your edge proxy to overwrite client IP headers. Accept forwarded headers only from trusted proxies with Traefik's `forwardedHeaders.trustedIPs`. Do not use a header that clients can set themselves.

GTFO checks for an active block before matching the path. Only matching requests create scan history. Routers that use the same middleware name share history and blocks when they use the same storage backend. With `MEMORY` storage, each Traefik replica keeps its own state, and a restart clears it. With `REDIS` storage, replicas that use the same Redis database and key prefix share history and blocks for that middleware name.
