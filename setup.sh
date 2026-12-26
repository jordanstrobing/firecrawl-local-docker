#!/usr/bin/env bash
# Starts or updates the server, and prints how to connect your agents.
#   ./setup.sh             agents on this machine only
#   ./setup.sh HOSTNAME    also agents on other devices, which reach it as HOSTNAME
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

if (($# > 1)) || [[ ${1:-} == -* ]]; then
  sed -n '2,4s/^# //p' "$0" >&2
  exit 2
fi
if ! docker compose version > /dev/null 2>&1; then
  echo "This needs Docker with Compose: https://docs.docker.com/engine/install/" >&2
  exit 1
fi
engine=$(docker version --format '{{.Server.Version}}')
if ((${engine%%.*} < 28)); then
  echo "This needs Docker 28 or newer, not $engine: older versions can let others on your network reach ports published on 127.0.0.1." >&2
  exit 1
fi

# setting NAME: its value in .env
setting() { [[ ! -f .env ]] || sed -n "s/^$1=//p" .env | tail -1; }
# set NAME VALUE: replaces it in .env, or adds it
set_setting() {
  local rest=
  if [[ -f .env ]]; then rest=$(grep -v "^$1=" .env || true); fi
  (umask 077 && printf '%s\n' ${rest:+"$rest"} "$1=$2" > .env.new)
  mv .env.new .env
}

if [[ -z $(setting FIRECRAWL_LOCAL_TOKEN) ]]; then
  set_setting FIRECRAWL_LOCAL_TOKEN "$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
fi
if [[ -n ${1:-} ]]; then set_setting FIRECRAWL_HOSTNAME "$1"; fi

docker compose up --detach --pull always --wait

host=$(setting FIRECRAWL_HOSTNAME)
url="http://${host:-127.0.0.1}:3002/mcp"
cat << END

Firecrawl Local is running. Connect your agents, on the machine they run on, with the token in the command:

Claude Code
  claude mcp add --scope user --transport http firecrawl-local $url --header "Authorization: Bearer $(setting FIRECRAWL_LOCAL_TOKEN)"

Codex, Cursor, OpenCode and others (needs Node.js)
  npx add-mcp $url --name firecrawl-local --global --header "Authorization: Bearer $(setting FIRECRAWL_LOCAL_TOKEN)"

Then start a new session and ask: Read https://example.com with Firecrawl.
END
