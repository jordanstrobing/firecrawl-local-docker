# Security

## Reporting a vulnerability

Report one in this image privately, with **Report a vulnerability** on this repository's [Security tab](https://github.com/jordanstrobing/firecrawl-local-docker/security). Report one in Firecrawl Local itself to Firecrawl, at help@firecrawl.com.

## What could go wrong, and what's in the way

**A page attacks the browser.** Chromium keeps its own sandbox. Around it, the container is read-only and runs as a normal user with no capabilities and no way to gain any. The server's secrets aren't in Chromium's environment. `browse` has a Chromium of its own, with the same protection, that ends when nobody uses it.

**A page uses the server to reach your network.** Firecrawl Local, and the proxy that `browse` is forced through, refuse localhost and private addresses, and always refuse link-local and cloud-metadata addresses, also after redirects. Two settings weaken this:

- `FIRECRAWL_LOCAL_ALLOW_PRIVATE: "true"` allows private addresses. A page with hidden instructions could then steer an agent to your router.
- A proxy variable such as `HTTPS_PROXY`, set for the container, [bypasses Firecrawl Local's check](https://github.com/firecrawl/firecrawl/issues/5942).

**A page gives your agent instructions.** The server tells agents to treat pages as untrusted, but can't make them. If you let an agent open any URL without asking, such a page could get it to send data out inside a URL. Keep approvals on for agents that handle secrets. `browse` leaves out most hidden text, where such instructions often are, but not all of it: white text on white still shows, for example. It's marked as a tool that can change things, so that agents can ask you first.

**An agent does something with your account.** Agents are only signed in if you add cookies, in `browse` only, and only when they open that site themselves. Other sites' pages can't send forms with them. Each page that's opened gets its own copy, and what the site changes in it isn't kept. An agent that follows a page's instructions could still do anything that account can. Leave out accounts for email, money and work.

**A library is malicious.** `read_library` downloads packages only from npm, PyPI, crates.io, Go's module proxy, Maven Central (or Google's copy of it, when it refuses), RubyGems and GitHub. It reads them in memory, with limits on their size, and never installs or runs anything. Their text is as untrusted as a page's.

**Someone else uses your server.** It listens on `127.0.0.1` unless you change that, and doesn't start for other devices without a token. Every request needs the token, `/mcp` and `/health` included, and has to use a host name the server knows, which stops websites from reaching it through your browser. The gateway leaves both to Firecrawl Local: it asks Firecrawl Local, so there's one set of rules.

**An update is malicious or broken.** A new Firecrawl Local release waits three days before it's built. An image is published only after it passes the smoke tests, with an attestation that ties it to this repository's workflow.

## The seccomp profile

[`seccomp_profile.json`](../seccomp_profile.json) limits which system calls the container can make. It's [Docker's default](https://github.com/moby/profiles/blob/seccomp/v0.3.0/seccomp/default.json) plus three rules at the end, for Chromium's sandbox:

| Call | Allowed |
| --- | --- |
| `clone` | With new user, process and network namespaces. Not mount, cgroup, host name or IPC namespaces. |
| `unshare` | Only for a new user namespace. |
| `chroot` | Always, but it needs a capability that processes only have inside such a namespace. |

`clone3` stays refused, because seccomp can't see its flags. Chromium falls back to `clone`.

What's left: code that takes over a process in the container can create a user namespace, and so reach more of the kernel than in a default container. The alternative, `--no-sandbox`, would be worse, because then a single Chromium bug is enough. Keep the host's kernel up to date.

To move to a newer Docker default, replace everything but those three rules, then run the [smoke tests](../test/smoke.sh), which check that the sandbox works and that the other namespaces are refused.
