# Firecrawl Local in Docker

[![build](https://github.com/jordanstrobing/firecrawl-local-docker/actions/workflows/build.yml/badge.svg)](https://github.com/jordanstrobing/firecrawl-local-docker/actions/workflows/build.yml)

Lets AI agents like Claude Code and Codex read the web through your own hardware, privately.

[Firecrawl Local](https://docs.firecrawl.dev/quickstarts/firecrawl-local) is Firecrawl's open-source scraper: it turns web pages, PDFs and Office documents into clean markdown. This project puts it in a locked-down Docker image for `amd64` and `arm64`, with a headless Chromium for JavaScript pages and an [MCP](https://modelcontextprotocol.io) server that agents connect to directly. Thanks to the Firecrawl team for open-sourcing it.

- **Private.** Pages go from the website to your server to your agent, and libraries and repositories come straight from their official source. No account and no credits.
- **More than reading.** Agents can also click, fill in forms and page through results, in the server's own browser.
- **Small answers.** Agents ask a long page or a whole site a question and get the passages about it, not all of the text.
- **One command to connect.** Nothing to install where your agents run.
- **Recovers by itself.** If Chromium or Firecrawl Local gets stuck, it's restarted.

## Setup

You need Docker 28 or newer with Compose, and git, in a Linux, macOS or WSL2 shell. A machine at home, such as your computer or a Raspberry Pi, works better than a cloud server: sites block datacenter addresses more often. It's tested on Linux; Docker Desktop should work but isn't tested.

```bash
git clone https://github.com/jordanstrobing/firecrawl-local-docker && cd firecrawl-local-docker
./setup.sh
```

This starts the server and prints the command that connects your agents. For Claude Code, it looks like this:

```bash
claude mcp add --scope user --transport http firecrawl-local http://127.0.0.1:3002/mcp --header "Authorization: Bearer <token>"
```

Start a new session and ask: *Read https://example.com with Firecrawl.*

### Agents on other devices

The server only listens on its own machine. To reach it from others, install [Tailscale](https://tailscale.com) on both, then run this on the server, with its name from `tailscale status`:

```bash
tailscale serve --bg --tcp 3002 tcp://127.0.0.1:3002
./setup.sh myserver
```

Run the command it prints on the device where your agents are. Without Tailscale, see `FIRECRAWL_BIND_ADDRESS` below.

## What agents can do

| Tool | |
| --- | --- |
| `read_page` | Read a page, PDF or Office document. Long ones come in parts, with an outline of the rest. With `find`, returns only the passages about a question, some keywords or exact text. Leaves out the addresses of pictures and footnotes, which can be half of a page's text. A missing page comes back with the closest real addresses. GitHub, Stack Overflow, npm and posts on X are read through their official APIs, so they aren't blocked. |
| `browse` | Use a page like a person: click, fill in, choose, scroll, repeat until something appears. The agent gets the page as text, with a number for everything it can use, then only what each step changed. |
| `map_site` | List a site's URLs to find the right page. |
| `search_site` | Look for something on a whole site. Picks the likeliest pages from its sitemap and `llms.txt`, reads a few at a time until one has the answer, and returns the passages about it. |
| `read_library` | Look inside a library's newest release on npm, PyPI, crates.io, Go's module proxy, Maven Central or RubyGems, or any public GitHub repository: its code, documentation and changelog. With `since`, shows what changed after the version you use, even without a changelog. |
| `search_issues` | Find a problem or error message in a GitHub project's issues: the closest ones, how they ended, and the replies most likely to have the fix. |
| `screenshot` | See how a page looks. |
| `search_web` | Search the web, or Firecrawl's indexes of code, research, US law and PDFs. Only there if you turn on `FIRECRAWL_CLOUD`; agents usually have their own search. |

Searches match meaning as well as words, so "send a picture" finds "encode the image". That uses [blink-8M](https://huggingface.co/minishlab/blink-8M), a 30 MB model in the image that needs no GPU and is made for English. Questions in scripts such as Korean or Chinese match by words only.

Compared with the official `firecrawl-mcp` 3.47.0 on the same server, in characters the agent has to take in:

| | `firecrawl-mcp` | This server |
| --- | ---: | ---: |
| Tool definitions | 177,836 | 5,974 |
| Find a setting in a long page, with the text around it | 206,626 | 4,957 |
| Find the pages about a topic | 3,523 | 238 |
| Find a setting without knowing the page | 210,149 | 4,621 |

Measured in December 2026 on Claude Code's documentation. The last row counts `firecrawl-mcp`'s two calls, to list the pages and read the right one, against one here. Some agents, Claude Code included, load tool definitions only when they need them, so they save less on the first row.

`read_library` exists because search engines and an agent's memory lag behind releases. An agent (GLM 5.3 Flash) with these tools answered 20 questions about recent releases of 12 libraries: 13 right without it, in 5.0 calls each, and 19 or 20 with it, depending on the run, in 1.2 to 1.6. I took the questions from those releases, and some documentation sites weren't reachable in the test, so expect a smaller gain.

The same agent tried 14 tasks for the newer abilities, such as signing in, paging through results, reading a post on X and finding a PyTorch option: 13 or 14 right, depending on the run, against 7 with the version before them. Six were on small sites I made for this, so real ones will be harder.

Firecrawl's [REST API](https://docs.firecrawl.dev/api-reference/v2-introduction) is on the same port, so its SDKs work too, for example `Firecrawl(api_url="http://127.0.0.1:3002", api_key="<token>")` in Python. AI extraction (`json`, `summary`) and the API's browser actions only exist in Firecrawl Cloud; agents have `browse` instead.

## Sites that block it

Firecrawl Local tells sites what it is, and this image doesn't disguise it. To be blocked less:

- Run it at home rather than on a cloud server.
- Leave its description of its browser alone. The gateway keeps it accurate, because sites distrust a browser that claims to be another one.
- Prefer `search_site` to reading many pages. It loads as few as it can, reuses them for 15 minutes, and stops when a site says it's too much.
- Sites that offer an official way in, such as GitHub and Stack Overflow, are read that way without any setup.
- Set `FIRECRAWL_CLOUD=auto`, and Firecrawl's cloud fetches the pages that still refuse your server. It needs no account, but Firecrawl sees their addresses.

Some sites can't be read honestly without paying or signing in. The agent is told so, and to look elsewhere or ask you.

## Pages behind a login

By default agents aren't signed in anywhere. To let `browse` use an account of yours, export that site's cookies from your browser with an extension that writes `cookies.txt`, save them as `logins/cookies.txt` next to `compose.yaml`, and add this to `compose.override.yaml`:

```yaml
services:
  firecrawl-local:
    environment:
      BROWSE_COOKIES: /logins/cookies.txt
    volumes:
      - ./logins:/logins:ro
```

Then run `sudo chown -R 10001 logins && sudo chmod -R go= logins`, so that only the server can read them, and `./setup.sh`. Whoever has these cookies has the account, and so does any agent that uses the server. Only add accounts that can't do much harm, and export only the site you mean. Check that the site allows automated use. `read_page` never uses them.

## Configuration

Set these in the server's `.env`, then run `./setup.sh` again.

| Variable | Default | |
| --- | --- | --- |
| `FIRECRAWL_LOCAL_TOKEN` | made by `setup.sh` | The password every request must send. |
| `FIRECRAWL_HOSTNAME` | `localhost` | The name other devices use for the server; `./setup.sh NAME` sets it. Requests to any other name are refused, except `localhost` and `127.0.0.1`. |
| `FIRECRAWL_BIND_ADDRESS` | `127.0.0.1` | The address to listen on, if you don't use `tailscale serve`. Traffic to it, including the token, isn't encrypted, so use it only on a network you trust. It must exist when Docker starts. |
| `FIRECRAWL_CLOUD` | `off` | `search` sends web searches to Firecrawl Cloud, [free up to a daily limit](https://www.firecrawl.dev/changelog/firecrawl-local-free-search). `auto` sends every request the server can't handle itself, including pages that block it. |
| `FIRECRAWL_API_KEY` | | Your Firecrawl key, for higher limits on those cloud features. |
| `GITHUB_TOKEN` | | Raises GitHub's limit from 60 requests an hour to 5,000, and makes `search_issues` match meaning. Use a [fine-grained token](https://github.com/settings/personal-access-tokens/new) with access to public repositories only: agents can read whatever it can. |

For [other Firecrawl Local settings](https://docs.firecrawl.dev/quickstarts/firecrawl-local#configuration), create `compose.override.yaml` next to `compose.yaml`. Compose merges it in automatically:

```yaml
services:
  firecrawl-local:
    environment:
      FIRECRAWL_LOCAL_ALLOW_PRIVATE: "true" # read sites on your own network
```

## Updating

```bash
git pull && ./setup.sh
```

This keeps your token and settings, so your agents stay connected.

To update automatically, use an updater such as [Dockhand](https://dockhand.pro) or [What's Up Docker](https://github.com/getwud/wud), and remove old images now and then with `docker image prune`. Updaters only pull the image, so run `git pull` when a [release](https://github.com/jordanstrobing/firecrawl-local-docker/releases) changes `compose.yaml` or `seccomp_profile.json`.

A new image is published within a day of a new Chromium or a Debian update to anything inside it, and three days after a new Firecrawl Local release, so a bad release can be pulled before it reaches you. `latest` is the newest build, `0.1.0` the newest build of that version, and tags like `0.1.0-202611182337` name a single build. To pin or roll back, set `image:` in `compose.override.yaml` to a digest, such as `ghcr.io/jordanstrobing/firecrawl-local-docker@sha256:…`, which no one can change.

Coming from the version that used `firecrawl-mcp` and a skill? It keeps working. To switch, remove them where your agents run, then connect with the command `./setup.sh` prints:

```bash
npx add-mcp remove firecrawl-local -g && npx skills remove firecrawl-local -g
```

## Uninstall

```bash
docker compose down --volumes        # on the server, in this folder
tailscale serve --tcp 3002 off       # if you used Tailscale
claude mcp remove --scope user firecrawl-local   # where your agents run
npx add-mcp remove firecrawl-local -g            # the same, for other agents
```

## Troubleshooting

`docker compose logs` shows what the server did, including any restart of Firecrawl Local and why.

| You see | Fix |
| --- | --- |
| `401` or `UNAUTHORIZED` | The token is missing or doesn't match the server's `.env`. Run `./setup.sh` to see the right command. |
| `403` or `HOST_NOT_ALLOWED` | The URL uses a name the server doesn't know. Run `./setup.sh NAME` with that name. |
| `firecrawl-local` already exists | Remove it first: `claude mcp remove --scope user firecrawl-local`. |
| Agents ask for Firecrawl credits | Another Firecrawl MCP server or skill is installed too. Remove it, or tell the agent to use `firecrawl-local`. |
| `No usable sandbox!` on JavaScript pages | The container isn't using `seccomp_profile.json`. Start it with this repository's `compose.yaml`. In Portainer or Unraid, deploy from this Git repository, or put the file next to the compose file. Debian 13's own Docker package (26) can also cause this; install Docker from [its own repository](https://docs.docker.com/engine/install/debian/). |

## Resources

The server uses about 45 MB of memory when it starts. JavaScript pages and screenshots start Chromium, which takes about 110 MB for one page and 140 MB for two at once on a Raspberry Pi 5. The image is about 250 MB to download. Compose caps the server at 2 GiB of memory.

## Security

Keep the port private: never publish it to the internet. The container runs read-only, without root or capabilities, Chromium keeps its sandbox, and nothing in it opens addresses on your own network. [Security](docs/SECURITY.md) explains what this protects against, what it doesn't, and how to report a vulnerability.

## How it's built

A [daily workflow](.github/workflows/build.yml) checks crates.io and Debian for updates. When something changed, it runs the [gateway's tests](gateway/gateway_test.go), builds both architectures on native runners, and runs the [smoke tests](test/smoke.sh) against the real `compose.yaml`. Only images that pass are published, after checking they're identical to the ones tested, and each comes with a build attestation. To check that an image was built by this repository's workflow from `main`:

```bash
gh attestation verify oci://ghcr.io/jordanstrobing/firecrawl-local-docker:latest --repo jordanstrobing/firecrawl-local-docker \
  --signer-workflow jordanstrobing/firecrawl-local-docker/.github/workflows/build.yml --source-ref refs/heads/main
```

To build and test it yourself on Linux, with Docker Compose 2.24.4 or newer, curl and jq:

```bash
docker build -t firecrawl-local .
test/smoke.sh firecrawl-local
```

[Product](docs/PRODUCT.md) says what this project is for and how its tools are designed.

## License

The packaging in this repository is [MIT](LICENSE), and `seccomp_profile.json` is based on Docker's, under the [Apache-2.0](licenses/Apache-2.0.txt) license. The image contains Firecrawl Local under the [AGPL-3.0](licenses/AGPL-3.0.txt), with the exact source and every Rust dependency's license at `/usr/share/doc/firecrawl-local/`, the licenses of the gateway's Go modules at `/usr/share/doc/gateway/`, and Chromium and Debian packages under their own licenses at `/usr/share/doc/<package>/copyright`. See [NOTICE](licenses/NOTICE).

This project is unofficial and not affiliated with Firecrawl. Report problems with Firecrawl Local itself [upstream](https://github.com/firecrawl/firecrawl/issues).
