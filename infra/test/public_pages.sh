#!/bin/sh
# Exercise the release Caddyfile against a local-only upstream that requires
# authentication. No host ports, network, real credentials or pulls.
set -eu
ops=$(cd "$(dirname "$0")/../operations" && pwd)
docker run --rm -i --network none --platform linux/amd64 --pull=never \
  --add-host api:127.0.0.1 --env DOMAIN=:8081 \
  --volume "$ops/Caddyfile:/etc/caddy/Caddyfile:ro" \
  --volume "$ops/public:/srv/app-info:ro" \
  --entrypoint sh "${CADDY_IMAGE:-caddy:2}" -eu <<'CHECK'
cp /etc/caddy/Caddyfile /tmp/Caddyfile
cat >> /tmp/Caddyfile <<'UPSTREAM'

:8080 {
    header X-Test-Upstream "{http.request.method}"
    respond "Authentication required" 401
}
UPSTREAM
caddy start --config /tmp/Caddyfile
request() {
    # Keep the TCP write side open until the proxy has received the upstream response.
    { printf '%s %s HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n' "$1" "$2"; sleep 0.2; } |
        nc -w 3 127.0.0.1 8081 > /tmp/response
    grep -q "^HTTP/1.1 $3 " /tmp/response || {
        echo "Unexpected status for $1 $2 (expected $3)" >&2
        head -n 1 /tmp/response >&2
        exit 1
    }
    if [ "$3" = 401 ]; then
        grep -iq "^X-Test-Upstream: $1" /tmp/response
    fi
}
for path in /privacy/ /support/ /app-info.css; do
    request GET "$path" 200
    case "$path" in
        /app-info.css) grep -iq '^Content-Type: text/css' /tmp/response ;;
        *) grep -iq '^Content-Type: text/html' /tmp/response
           grep -q 'mailto:spendablepartner@gmail.com' /tmp/response ;;
    esac
    request HEAD "$path" 200
    if grep -Eq 'mailto:|:root' /tmp/response; then exit 1; fi
    for method in POST PUT DELETE OPTIONS; do
        request "$method" "$path" 401
    done
done
request GET '/privacy/?lang=ja' 200
for path in / /privacy /support /privacy/index.html /support/index.html /privacy// /PRIVACY/ /%70rivacy/ /x/../privacy/ /app-info.css/ /health /withdrawal-request; do
    request GET "$path" 401
done
request PUT /account-deletion-request 401
echo "PASS: public documents and API routing"
CHECK
