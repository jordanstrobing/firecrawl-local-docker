FROM rust:1-slim-trixie AS build
# Empty means latest. CI passes exact versions so the labels match the contents.
ARG FIRECRAWL_LOCAL_VERSION
SHELL ["/bin/bash", "-eu", "-c"]
# hadolint ignore=SC2086
RUN cargo install firecrawl-local ${FIRECRAWL_LOCAL_VERSION:+--version =$FIRECRAWL_LOCAL_VERSION} --locked --root /out

# AGPL-3.0 §6: ship the binary's exact source (the .crate, with its Cargo.lock),
# plus the license files of every crate used to build it.
RUN doc=/out/share/doc/firecrawl-local; \
    mkdir -p "$doc/third-party"; \
    cp "$CARGO_HOME"/registry/cache/*/firecrawl-local-*.crate "$doc/"; \
    for dir in "$CARGO_HOME"/registry/src/*/*/; do \
      name=$(basename "$dir"); \
      license=$(sed -n '/^license *= *"/{s/^license *= *"\(.*\)"/\1/p;q;}' "$dir/Cargo.toml"); \
      printf '%s\t%s\n' "$name" "${license:-see files}" >> "$doc/third-party/CRATES.tsv"; \
      find "$dir" -maxdepth 1 -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'copyright*' \) \
        -exec sh -c 'mkdir -p "$1" && cp "$2" "$1/"' _ "$doc/third-party/$name" {} \; ; \
    done; \
    sort -o "$doc/third-party/CRATES.tsv" "$doc/third-party/CRATES.tsv"

FROM golang:1-trixie AS gateway
SHELL ["/bin/bash", "-euo", "pipefail", "-c"]
WORKDIR /src
COPY gateway/go.mod gateway/go.sum ./
RUN go mod download
# The model that lets searches match meaning, at a fixed version.
ADD --checksum=sha256:9fb42e7cbc2991e70d8b0e617d5cd51a6f8acbef733a1c7ef86b458917ea870c --chmod=644 https://huggingface.co/minishlab/blink-8M/resolve/ba7762055430a762ddaa820f27ce1595a8832783/model.safetensors /out/share/blink-8M/
ADD --checksum=sha256:37cd76732f3877bd1863b9dbc209984ebd70f8361e4e322f8d06426848e0ced1 --chmod=644 https://huggingface.co/minishlab/blink-8M/resolve/ba7762055430a762ddaa820f27ce1595a8832783/tokenizer.json /out/share/blink-8M/
ENV GATEWAY_MODEL=/out/share/blink-8M
COPY gateway/ ./
RUN go vet ./... && go test ./...
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/bin/gateway .; \
    doc=/out/share/doc/gateway; \
    mkdir -p "$doc"; \
    cp "$(go env GOROOT)/LICENSE" "$doc/LICENSE.go"; \
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' . | sort -u \
      | while read -r module dir; do mkdir -p "$doc/$module"; cp "$dir"/LICENSE* "$doc/$module/"; done

FROM debian:trixie-slim AS runtime
ARG FIRECRAWL_LOCAL_VERSION
ARG CHROMIUM_VERSION
# Chromium's headless shell: Debian's full chromium package drags in GTK and,
# through it, systemd (about 155 MB more) and uses twice the memory per page.
# Both Chromium packages are pinned together: apt only installs the newest
# chromium-common, so an older pin would fail. Nothing else is pinned, so every
# rebuild picks up Debian's security fixes.
# tini reaps Chromium's orphaned processes. No curl: the health check uses bash's
# /dev/tcp, so curl and libcurl (and their CVEs) stay out of the image.
# The fonts let screenshots show non-Latin scripts, CJK and emoji instead of
# empty boxes (about 70 MB); page text doesn't depend on them.
# Skip what a headless container never loads (about 220 MB): Mesa's GPU driver
# with LLVM and Z3 (libgbm only loads it when a GPU device exists), Vulkan's
# debug and mock layers, and the desktop browser's resources and locales.
# hadolint ignore=DL3008
RUN printf 'path-exclude=%s\n' '/usr/lib/*/libLLVM*' '/usr/lib/*/libgallium*' '/usr/lib/*/libz3.so*' \
      '/usr/lib/chromium/libVk*' '/usr/lib/chromium/resources.pak' '/usr/lib/chromium/chrome_*_percent.pak' \
      '/usr/lib/chromium/locales/*' > /etc/dpkg/dpkg.cfg.d/headless \
 && apt-get --error-on=any update \
 && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends \
      "chromium-headless-shell${CHROMIUM_VERSION:+=$CHROMIUM_VERSION}" \
      "chromium-common${CHROMIUM_VERSION:+=$CHROMIUM_VERSION}" \
      ca-certificates tini \
      fonts-liberation fonts-noto-core fonts-noto-color-emoji fonts-wqy-zenhei \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 10001 firecrawl \
 && useradd --uid 10001 --gid 10001 --create-home --shell /usr/sbin/nologin firecrawl

COPY --from=build /out/bin/firecrawl-local /usr/local/bin/firecrawl-local
COPY --from=build /out/share/doc/firecrawl-local/ /usr/share/doc/firecrawl-local/
COPY licenses/AGPL-3.0.txt /usr/share/doc/firecrawl-local/LICENSE
COPY --from=gateway /out/bin/gateway /usr/local/bin/gateway
COPY --from=gateway /out/share/doc/gateway/ /usr/share/doc/gateway/
COPY --from=gateway /out/share/blink-8M/ /usr/share/blink-8M/
COPY licenses/blink-8M.txt /usr/share/doc/blink-8M/LICENSE
# Web pages run in Chromium, so start it without the server's secrets.
COPY --chmod=755 <<'EOF' /usr/local/bin/chromium
#!/bin/sh
unset FIRECRAWL_LOCAL_TOKEN FIRECRAWL_API_KEY GITHUB_TOKEN
exec /usr/lib/chromium/chromium-headless-shell "$@"
EOF

LABEL org.opencontainers.image.title="Firecrawl Local (unofficial image)" \
      org.opencontainers.image.description="Firecrawl Local with Chromium. Not affiliated with Firecrawl." \
      org.opencontainers.image.source="https://github.com/jordanstrobing/firecrawl-local-docker" \
      org.opencontainers.image.version="${FIRECRAWL_LOCAL_VERSION}" \
      io.github.jordanstrobing.firecrawl-local-docker.chromium="${CHROMIUM_VERSION}"

# Firecrawl Local doesn't look for the headless shell by name.
ENV FIRECRAWL_CHROME_PATH=/usr/local/bin/chromium
# Scroll rendered pages, for content that only loads on the way down. Costs
# about half a second on tall ones.
ENV FIRECRAWL_LOCAL_SCROLL=1
ENV GATEWAY_MODEL=/usr/share/blink-8M
USER 10001:10001
WORKDIR /home/firecrawl
EXPOSE 3002
# /health needs the token like every other route. printf is a bash builtin, so
# the token never shows in the process list.
HEALTHCHECK --timeout=5s --start-period=15s --start-interval=1s \
  CMD ["bash", "-c", "exec 3<>/dev/tcp/127.0.0.1/3002 && printf 'GET /health HTTP/1.1\\r\\nHost: 127.0.0.1\\r\\nAuthorization: Bearer %s\\r\\nConnection: close\\r\\n\\r\\n' \"$FIRECRAWL_LOCAL_TOKEN\" >&3 && IFS= read -r -t 4 status <&3 && [[ $status == 'HTTP/1.'?' 200'* ]]"]
ENTRYPOINT ["/usr/bin/tini", "--", "gateway"]
CMD ["serve", "--host", "0.0.0.0"]
