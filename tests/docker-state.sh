#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
module=$(cd "$root" && go list -m)
plugin=/plugins-local/src/$module
backend=${1:-MEMORY}

case "$backend" in
MEMORY | REDIS) ;;
*)
    echo "usage: $0 [MEMORY|REDIS]" >&2
    exit 1
    ;;
esac

test_data=$(ruby -ryaml -rjson -e '
    manifest = YAML.load_file(ARGV[0])
    abort ".traefik.yml: import does not match go.mod" unless manifest.fetch("import") == ARGV[1]
    abort ".traefik.yml: expected type middleware" unless manifest.fetch("type") == "middleware"
    data = manifest.fetch("testData")
    abort ".traefik.yml: testData must be a mapping" unless data.is_a?(Hash)
    puts JSON.generate(data)
' "$root/.traefik.yml" "$module")

network=
containers=
redis_container=
network_created=

cleanup() {
    status=$?
    if [ "$status" -ne 0 ]; then
        for container in $containers; do
            echo "--- logs from $container" >&2
            docker logs "$container" >&2 || :
        done
        if [ -n "$redis_container" ]; then
            echo "--- logs from $redis_container" >&2
            docker logs "$redis_container" >&2 || :
        fi
    fi
    for container in $containers; do
        docker rm -f "$container" >/dev/null 2>&1 || :
    done
    if [ -n "$redis_container" ]; then
        docker rm -f "$redis_container" >/dev/null 2>&1 || :
    fi
    if [ -n "$network_created" ]; then
        docker network rm "$network" >/dev/null 2>&1 || :
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# Each curl invocation opens a new connection. Do not retry counted requests.
status_at() {
    curl -q --noproxy '*' -sS -o /dev/null -w '%{http_code}' --max-time 2 \
        -H "X-Test-Client-IP: $2" "$1$3"
}

wait_ready() {
    tries=0
    until [ "$(status_at "$1" 192.0.2.254 /a/ok 2>/dev/null)" = 200 ]; do
        tries=$((tries + 1))
        if [ "$tries" -ge 120 ]; then
            echo "Traefik at $1 did not become ready" >&2
            return 1
        fi
        sleep 0.25
    done
}

expect_at() {
    actual_status=$(status_at "$2" "$3" "$4")
    printf '%s %s %s: %s (expected %s)\n' "$2" "$3" "$4" "$actual_status" "$1"
    [ "$actual_status" = "$1" ]
}

wait_for_redis() {
    tries=0
    until [ "$(docker exec "$redis_container" redis-cli -a "$redis_password" --no-auth-warning ping 2>/dev/null)" = PONG ]; do
        tries=$((tries + 1))
        if [ "$tries" -ge 120 ]; then
            echo 'Redis did not become ready' >&2
            return 1
        fi
        sleep 0.25
    done
}

check_no_fallback() {
    for container in "$@"; do
        if docker logs "$container" 2>&1 | grep -q 'gtfo: Redis storage failed; using MEMORY'; then
            echo "unexpected memory fallback in $container while Redis was healthy" >&2
            return 1
        fi
    done
}

# Plugin output is timestamped and split across stdout and stderr. Match the
# message as a fixed substring so the logged prefix does not matter.
container_logs() {
    docker logs "$1" 2>&1
}

# Match both fixed fragments on one line without depending on the block duration.
log_matches() {
    if [ -n "${3-}" ]; then
        container_logs "$1" | grep -F -- "$2" | grep -Fq -- "$3"
    else
        container_logs "$1" | grep -Fq -- "$2"
    fi
}

wait_for_log() {
    tries=0
    until log_matches "$1" "$2" "${3-}"; do
        tries=$((tries + 1))
        if [ "$tries" -ge "${4:-120}" ]; then
            if [ -n "${3-}" ]; then
                echo "log entry matching both '$2' and '$3' did not appear in $1" >&2
            else
                echo "log line did not appear in $1: $2" >&2
            fi
            return 1
        fi
        sleep 0.25
    done
}

expect_no_blocked() {
    if log_matches "$1" "gtfo: blocked $2 for " ", path \"$3\""; then
        echo "repeated block was not suppressed in $1 for $2 on $3" >&2
        return 1
    fi
}

if [ "$backend" = MEMORY ]; then
    container=$(docker run -d -p 127.0.0.1::8100 -v "$root:$plugin:ro" \
        -e "GTFO_CATALOG_TEST_DATA=$test_data" \
        -e GTFO_STORAGE=MEMORY \
        -e GTFO_REDIS_URL= \
        -e GTFO_REDIS_TIMEOUT= \
        -e GTFO_REDIS_PREFIX= \
        traefik:3.7.13 \
        --entrypoints.web.address=:8100 \
        --experimental.localplugins.gtfo.modulename="$module" \
        --providers.file.filename="$plugin/tests/docker-state.yml" \
        --ping=true --ping.manualrouting=true)
    containers=$container
    base=http://$(docker port "$container" 8100/tcp)

    client=192.0.2.1
    other=192.0.2.2
    ignored=192.0.2.50
    ignored_cidr=198.51.100.1
    wait_ready "$base"
    expect_at 200 "$base" "$other" /catalog
    expect_at 200 "$base" "$ignored" /a/marker
    expect_at 200 "$base" "$ignored" /a/marker
    expect_at 200 "$base" "$ignored" /a/ok
    expect_at 200 "$base" "$ignored_cidr" /b/marker
    expect_at 200 "$base" "$ignored_cidr" /b/marker
    expect_at 200 "$base" "$ignored_cidr" /b/ok
    expect_at 200 "$base" "$client" /a/marker
    wait_for_log "$container" "gtfo: scan matched $client for \"/a/marker\", budget remaining 0"
    expect_at 200 "$base" "$client" /b/ok
    expect_at 403 "$base" "$client" /b/marker
    wait_for_log "$container" "gtfo: blocked $client for " ", path \"/b/marker\""
    # The ban and its log are shared across the routers; this repeat is suppressed.
    expect_at 403 "$base" "$client" /a/ok
    expect_at 200 "$base" "$other" /a/ok
    expect_at 200 "$base" "$other" /b/marker
    wait_for_log "$container" "gtfo: scan matched $other for \"/b/marker\", budget remaining 0"
    expect_no_blocked "$container" "$client" /a/ok

    echo 'Restarting Traefik with one ban and one pending scan'
    docker restart --timeout 1 "$container" >/dev/null
    base=http://$(docker port "$container" 8100/tcp)
    wait_ready "$base"
    expect_at 200 "$base" "$client" /a/ok
    expect_at 200 "$base" "$other" /a/marker
    wait_for_log "$container" "gtfo: scan matched $other for \"/a/marker\", budget remaining 0"
    expect_at 403 "$base" "$other" /b/marker
    wait_for_log "$container" "gtfo: blocked $other for " ", path \"/b/marker\""

    exit 0
fi

redis_password=gtfo-test-password
network=gtfo-state-$$
network_created=1
docker network create "$network" >/dev/null

redis_container=$(docker run -d --name "gtfo-redis-$$" --network "$network" --network-alias redis \
    -p 127.0.0.1::6379 redis:7.4-alpine --requirepass "$redis_password")
wait_for_redis

start_replica() {
    docker run -d --name "$1" --network "$network" -p 127.0.0.1::8100 \
        -v "$root:$plugin:ro" \
        -e "GTFO_CATALOG_TEST_DATA=$test_data" \
        -e GTFO_STORAGE=REDIS \
        -e "GTFO_REDIS_URL=redis://default:$redis_password@redis:6379/3" \
        -e GTFO_REDIS_TIMEOUT=1s \
        -e GTFO_REDIS_PREFIX=gtfo-test \
        traefik:3.7.13 \
        --entrypoints.web.address=:8100 \
        --experimental.localplugins.gtfo.modulename="$module" \
        --providers.file.filename="$plugin/tests/docker-state.yml" \
        --ping=true --ping.manualrouting=true
}

replica_a=$(start_replica "gtfo-a-$$")
containers=$replica_a
replica_b=$(start_replica "gtfo-b-$$")
containers="$containers $replica_b"
base_a=http://$(docker port "$replica_a" 8100/tcp)
base_b=http://$(docker port "$replica_b" 8100/tcp)
wait_ready "$base_a"
wait_ready "$base_b"

host_redis_url="redis://default:$redis_password@$(docker port "$redis_container" 6379/tcp)/3"
echo 'Running Redis-specific Go tests'
(cd "$root" && GTFO_TEST_REDIS_URL="$host_redis_url" go test -race -count=1 -run '^TestRedisStorage$' .)

# The Go test loads the Lua script into Redis. Clear it so the Traefik requests
# below exercise the NOSCRIPT path and the EVAL fallback.
docker exec "$redis_container" redis-cli -a "$redis_password" --no-auth-warning SCRIPT FLUSH >/dev/null

client_a=192.0.2.1
client_b=192.0.2.2

expect_at 200 "$base_a" "$client_a" /a/marker
wait_for_log "$replica_a" "gtfo: scan matched $client_a for \"/a/marker\", budget remaining 0"
expect_at 403 "$base_b" "$client_a" /a/marker
wait_for_log "$replica_b" "gtfo: blocked $client_a for " ", path \"/a/marker\""
# Replica A logs this first block for the client. Replica B has already logged
# the new ban, so its own repeat is checked after the re-ban below.
expect_at 403 "$base_a" "$client_a" /b/ok
wait_for_log "$replica_a" "gtfo: blocked $client_a for " ", path \"/b/ok\""
expect_at 403 "$base_b" "$client_a" /b/ok
check_no_fallback "$replica_a" "$replica_b"

echo 'Checking that a second ban within a minute does not repeat the block log'
ban_keys=$(docker exec "$redis_container" redis-cli -a "$redis_password" --no-auth-warning -n 3 \
    --scan --pattern 'gtfo-test:*:ban')
ban_total=$(printf '%s\n' "$ban_keys" | sed '/^$/d' | wc -l | tr -d ' ')
if [ "$ban_total" -ne 1 ]; then
    echo "expected one Redis ban key, found $ban_total" >&2
    exit 1
fi
ban_key=$(printf '%s\n' "$ban_keys" | sed -n '1p')
docker exec "$redis_container" redis-cli -a "$redis_password" --no-auth-warning -n 3 \
    EXPIRE "$ban_key" 0 >/dev/null

expect_at 200 "$base_b" "$client_a" /b/marker
wait_for_log "$replica_b" "gtfo: scan matched $client_a for \"/b/marker\", budget remaining 0"
expect_at 403 "$base_b" "$client_a" /b/marker
expect_at 200 "$base_b" "$client_b" /a/marker
wait_for_log "$replica_b" "gtfo: scan matched $client_b for \"/a/marker\", budget remaining 0"
expect_no_blocked "$replica_b" "$client_a" /b/marker
expect_no_blocked "$replica_b" "$client_a" /b/ok

echo 'Restarting both Traefik replicas with one ban and one pending scan'
docker restart --timeout 1 "$replica_a" "$replica_b" >/dev/null
base_a=http://$(docker port "$replica_a" 8100/tcp)
base_b=http://$(docker port "$replica_b" 8100/tcp)
wait_ready "$base_a"
wait_ready "$base_b"
expect_at 403 "$base_a" "$client_b" /a/marker
wait_for_log "$replica_a" "gtfo: blocked $client_b for " ", path \"/a/marker\""
expect_at 403 "$base_b" "$client_a" /b/ok
wait_for_log "$replica_b" "gtfo: blocked $client_a for " ", path \"/b/ok\""

echo 'Stopping Redis to prove the runtime fallback'
docker stop "$redis_container" >/dev/null

client_c=192.0.2.3
expect_at 200 "$base_a" "$client_c" /a/marker
expect_at 403 "$base_a" "$client_c" /a/marker
expect_at 403 "$base_a" "$client_c" /b/ok

client_d=192.0.2.4
expect_at 200 "$base_b" "$client_d" /a/marker
expect_at 403 "$base_b" "$client_d" /a/marker
expect_at 403 "$base_b" "$client_d" /b/ok

echo 'Checking that each replica has its own fallback state'
expect_at 200 "$base_b" "$client_c" /a/ok
expect_at 200 "$base_a" "$client_d" /a/ok

echo 'Restarting replica B while Redis is down'
docker restart --timeout 1 "$replica_b" >/dev/null
base_b=http://$(docker port "$replica_b" 8100/tcp)
wait_ready "$base_b"
client_e=192.0.2.5
expect_at 200 "$base_b" "$client_e" /a/marker
expect_at 403 "$base_b" "$client_e" /a/marker
expect_at 403 "$base_b" "$client_e" /b/ok
expect_at 200 "$base_a" "$client_e" /a/ok

echo 'Starting Redis again to prove automatic recovery'
docker start "$redis_container" >/dev/null
wait_for_redis
# The retry interval is one minute, so allow up to two minutes for recovery.
wait_for_log "$replica_a" 'gtfo: reconnected to Redis' '' 480
wait_for_log "$replica_b" 'gtfo: reconnected to Redis' '' 480

echo 'Checking that only Redis bans remain and replicas share new scans'
expect_at 200 "$base_a" "$client_c" /b/ok
expect_at 200 "$base_b" "$client_e" /b/ok
expect_at 403 "$base_a" "$client_a" /b/ok
expect_at 403 "$base_b" "$client_a" /b/ok

client_f=192.0.2.6
expect_at 200 "$base_a" "$client_f" /a/marker
wait_for_log "$replica_a" "gtfo: scan matched $client_f for \"/a/marker\", budget remaining 0"
expect_at 403 "$base_b" "$client_f" /a/marker
wait_for_log "$replica_b" "gtfo: blocked $client_f for " ", path \"/a/marker\""
