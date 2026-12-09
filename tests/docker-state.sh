#!/bin/sh
set -eu

root=$(CDPATH='' cd "$(dirname "$0")/.." && pwd)
module=$(cd "$root" && go list -m)
plugin=/plugins-local/src/$module
test_data=$(ruby -ryaml -rjson -e '
    manifest = YAML.load_file(ARGV[0])
    abort ".traefik.yml: import does not match go.mod" unless manifest.fetch("import") == ARGV[1]
    abort ".traefik.yml: expected type middleware" unless manifest.fetch("type") == "middleware"
    data = manifest.fetch("testData")
    abort ".traefik.yml: testData must be a mapping" unless data.is_a?(Hash)
    puts JSON.generate(data)
' "$root/.traefik.yml" "$module")
container=$(docker run -d -p 127.0.0.1::8100 -v "$root:$plugin:ro" \
    -e "GTFO_CATALOG_TEST_DATA=$test_data" traefik:3.7.13 \
    --entrypoints.web.address=:8100 \
    --experimental.localplugins.gtfo.modulename="$module" \
    --providers.file.filename="$plugin/tests/docker-state.yml" \
    --ping=true --ping.manualrouting=true)
cleanup() {
    if [ "$?" -ne 0 ]; then
        docker logs "$container" >&2 || :
    fi
    docker rm -f "$container" >/dev/null
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM

# Each curl invocation opens a new connection. Do not retry counted requests.
status() {
    curl -q --noproxy '*' -sS -o /dev/null -w '%{http_code}' --max-time 2 \
        -H "X-Test-Client-IP: $1" "$base$2"
}

wait_ready() {
    base="http://$(docker port "$container" 8100/tcp)"
    tries=0
    until [ "$(status 192.0.2.254 /a/ok 2>/dev/null)" = 200 ]; do
        tries=$((tries + 1))
        if [ "$tries" -ge 60 ]; then
            echo 'Traefik did not become ready' >&2
            return 1
        fi
        sleep 0.25
    done
}

expect() {
    expected_status=$1
    client_ip=$2
    route_path=$3
    actual_status=$(status "$client_ip" "$route_path")
    printf '%s %s: %s (expected %s)\n' "$client_ip" "$route_path" "$actual_status" "$expected_status"
    [ "$actual_status" = "$expected_status" ]
}

client=192.0.2.1
other=192.0.2.2
ignored=192.0.2.50
ignored_cidr=198.51.100.1
wait_ready
expect 200 "$other" /catalog
expect 200 "$ignored" /a/marker
expect 200 "$ignored" /a/marker
expect 200 "$ignored" /a/ok
expect 200 "$ignored_cidr" /b/marker
expect 200 "$ignored_cidr" /b/marker
expect 200 "$ignored_cidr" /b/ok
expect 200 "$client" /a/marker
expect 200 "$client" /b/ok
expect 403 "$client" /b/marker
expect 403 "$client" /a/ok
expect 200 "$other" /a/ok
expect 200 "$other" /b/marker

echo 'Restarting Traefik with one ban and one pending scan'
docker restart --timeout 1 "$container" >/dev/null
wait_ready
expect 200 "$client" /a/ok
expect 200 "$other" /a/marker
expect 403 "$other" /b/marker
