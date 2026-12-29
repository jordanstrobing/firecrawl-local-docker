# Product

Firecrawl Local in Docker lets an AI agent read the web through its user's own hardware. It's for one person or a household, on a machine they own.

## What matters, in order

1. **Private and safe by default.** Nothing goes to a third party, and nothing is reachable from outside the machine, unless the user turns it on.
2. **It keeps working.** The user set it up once and forgot about it. It updates and recovers without them.
3. **Agents get the answer in few tokens.** What an agent reads costs its user money and attention.
4. **Setup takes one command.**

## What it isn't

- A fork of Firecrawl Local. Scraping bugs get fixed upstream. The gateway works around one only if it stops people from reading pages, and links the issue so that the workaround can go when the fix arrives.
- A hosted or multi-user service: there's one token, and no accounts, quotas or usage tracking.
- A way around sites that block scrapers. It says what it is, loads as few pages as it can, uses a site's official API where there is one, and leaves the rest to Firecrawl's cloud if the user turns that on.

## Tools

- Every tool works with the cloud off, except `search_web`, which isn't listed then.
- A tool earns its place by doing something the others can't. Prefer a better answer to a new option.
- Together, the definitions stay under 6,000 characters. A test checks this.
- An answer that has to be cut says what's missing and how to get it.
- A page that couldn't be read is an error that says why, never an empty success.
- Every tool answers within 50 seconds, because agents give up after about a minute.
- Firecrawl's REST API keeps working unchanged next to them.
