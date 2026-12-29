#!/usr/bin/env bash
# Usage: test/smoke.sh IMAGE
# Requires Docker Compose 2.24.4+, curl and jq.
set -euo pipefail

export SMOKE_IMAGE=${1:?usage: test/smoke.sh IMAGE}
project="firecrawl-smoke-$$-$RANDOM"
export FIRECRAWL_LOCAL_TOKEN=smoke-test-token
export FIRECRAWL_HOSTNAME=firecrawl.test
export FIRECRAWL_API_KEY=
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
compose=(docker compose -p "$project" --env-file /dev/null -f "$here/../compose.yaml" -f "$here/compose.yaml")

cleanup() {
  local status=$?
  if (( status != 0 )); then "${compose[@]}" logs --tail 40 >&2 || true; fi
  "${compose[@]}" down --volumes >/dev/null 2>&1 || true
}
trap cleanup EXIT

"${compose[@]}" up -d --wait --wait-timeout 60
[[ $("${compose[@]}" exec -T firecrawl-local id -u) == 10001 ]]
"${compose[@]}" exec -T firecrawl-local sh -ec '
  grep -q "^NoNewPrivs:[[:space:]]*1$" /proc/self/status
  grep -q "^CapBnd:[[:space:]]*0000000000000000$" /proc/self/status
  # The seccomp profile gives Chromium a user namespace, but nothing a way to
  # mount or to chroot outside one.
  unshare --user true
  if unshare --user --mount true 2>/dev/null || /usr/sbin/chroot / /bin/true 2>/dev/null; then
    echo "The container can create a mount namespace, or chroot" >&2
    exit 1
  fi
'
api="http://$("${compose[@]}" port firecrawl-local 3002)"
site=http://fixture.test:8000

expect_status() {
  local expected=$1 actual
  shift
  actual=$(curl -sS -o /dev/null -w '%{http_code}' --max-time 10 "$@")
  if [[ "$actual" != "$expected" ]]; then
    printf 'Expected HTTP %s, got %s (%s)\n' "$expected" "$actual" "$*" >&2
    return 1
  fi
}

request() {
  local route=$1
  shift
  local response
  if ! response=$(curl --fail-with-body -sS --max-time 60 "$api/$route" \
      -H "Authorization: Bearer $FIRECRAWL_LOCAL_TOKEN" \
      -H 'Content-Type: application/json' "$@"); then
    printf '%s\n' "$response" >&2
    return 1
  fi
  printf '%s\n' "$response"
}

if docker run --rm "$SMOKE_IMAGE" >/dev/null 2>&1; then
  printf 'It started for other devices without a token\n' >&2
  exit 1
fi
expect_status 401 "$api/health"
expect_status 401 -H 'Authorization: Bearer wrong' "$api/health"
expect_status 403 -H "Authorization: Bearer $FIRECRAWL_LOCAL_TOKEN" -H 'Host: unknown.test' "$api/health"
request health -H 'Host: firecrawl.test:3002' | jq -e '.status == "ok" and .engine == "firecrawl-local" and (.version | length > 0)' >/dev/null
expect_status 501 -H "Authorization: Bearer $FIRECRAWL_LOCAL_TOKEN" \
  -H 'Content-Type: application/json' -d '{"query":"example"}' "$api/v2/search"
expect_status 403 -H "Authorization: Bearer $FIRECRAWL_LOCAL_TOKEN" \
  -H 'Content-Type: application/json' -d '{"url":"http://169.254.169.254/latest/meta-data/"}' "$api/v2/scrape"
printf 'Passed authentication, Host allowlist, container health, cloud-off mode and metadata blocking\n'

request v2/scrape -d "{\"url\":\"$site/static.html\",\"formats\":[\"markdown\"]}" \
  | jq -e '.success and (.data.markdown | contains("static-marker-7f3a"))' >/dev/null
printf 'Passed the Firecrawl API\n'

# call TOOL ARGUMENTS: the text an agent gets from a tool. Fails if it's an error.
call() {
  local response
  response=$(request mcp -H 'Accept: application/json, text/event-stream' \
    -d "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$1\",\"arguments\":$2}}")
  jq -r '.result.content[] | .text // "image \(.mimeType) \(.data[:11])"' <<<"$response"
  jq -e '.result.isError != true' <<<"$response" >/dev/null
}
# expect TEXT TOOL ARGUMENTS
expect() {
  local answer
  if ! answer=$(call "$2" "$3") || [[ "$answer" != *"$1"* ]]; then
    printf 'Expected "%s" from %s %s, got:\n%s\n' "$1" "$2" "$3" "$answer" >&2
    return 1
  fi
}

expect_status 401 -X POST "$api/mcp"
expect static-marker-7f3a read_page "{\"url\":\"$site/static.html\"}"
expect pdf-marker-4b2d read_page "{\"url\":\"$site/document.pdf\"}"
# The server has to notice on its own that this page needs Chromium.
expect js-marker-c91e read_page "{\"url\":\"$site/js.html\"}"
expect /js.html map_site "{\"url\":\"$site/static.html\"}"
expect js-marker-c91e search_site "{\"url\":\"$site/\",\"find\":\"JS-MARKER\"}"
expect 'image image/png iVBORw0KGgo' screenshot "{\"url\":\"$site/js.html\"}"
if answer=$(call read_page "{\"url\":\"$site/missing.html\"}") || [[ "$answer" != *'HTTP 404'* ]]; then
  printf 'A missing page was reported as readable:\n%s\n' "$answer" >&2
  exit 1
fi
order='["click Accept all","fill Full name Ada Lovelace","fill Email a@b.test","fill Delivery 2026-12-30","fill Password 123","select Size Large","click Gift wrap","click Order"]'
answer=$(call browse "{\"page\":\"$site/shop.html\",\"do\":$order}")
if [[ "$answer" != *'ordered Ada Lovelace,a@b.test,2026-12-30,3,Large,true'* || "$answer" == *-instruction* ]]; then
  printf 'A form was not filled in as asked, or hidden text was shown:\n%s\n' "$answer" >&2
  exit 1
fi
page=$(sed -n 's/^page \([a-z0-9]*\): .*/\1/p' <<<"$answer")
expect inner-clicked browse "{\"page\":\"$page\",\"do\":[\"click Inner button\"]}"
expect country-Chile browse "{\"page\":\"$page\",\"do\":[\"select Country Chile\"]}"
expect coupon-X9 browse "{\"page\":\"$page\",\"do\":[\"fill Coupon X9\",\"click Apply\"]}"
expect 'The answer was Cancel' browse "{\"page\":\"$page\",\"do\":[\"click Remove everything\"]}"
expect static-marker-7f3a browse "{\"page\":\"$page\",\"do\":[\"click Terms\"]}"
printf 'Passed the MCP tools: HTML, PDF, JavaScript, map, site search, screenshot, a missing page and a form\n'

# https://github.com/firecrawl/firecrawl/issues/6389
# shellcheck disable=SC2016 # expands in the container
"${compose[@]}" exec -T firecrawl-local sh -c '
  for process in /proc/[0-9]*; do
    if grep -qa "^/usr/lib/chromium/" "$process/cmdline" 2>/dev/null; then kill -9 "${process#/proc/}" 2>/dev/null || true; fi
  done'
expect js-marker-c91e read_page "{\"url\":\"$site/js.html\"}"
answer=$(call browse "{\"page\":\"$site/shop.html\"}")
if [[ "$answer" != *'Accept all'* || "$answer" == *invitation-declined* ]]; then
  printf 'Opening a page clicked something on it:\n%s\n' "$answer" >&2
  exit 1
fi
printf 'Passed recovery from a Chromium crash\n'
