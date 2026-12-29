---
name: verify
description: Test a change to this repository end to end, in the real container. Use before calling a change done.
---

Build the image and run the smoke tests:

```bash
docker build -t firecrawl-local:dev . && test/smoke.sh firecrawl-local:dev
```

They only cover the basics. Then use the change the way an agent would: start the server with `compose.yaml` and the new image, connect to `/mcp`, and call the tools it affects on real sites. Judge the answers as the agent that has to work with them: is what it needs there, is anything there that it doesn't need, and does an error say what to do next?

Try to break it: a very long page, a PDF, a page that needs JavaScript, a missing page, a wrong token, and Chromium killed halfway.

Report what you ran and what came back. If something couldn't be tested here, such as the other architecture, say so.
