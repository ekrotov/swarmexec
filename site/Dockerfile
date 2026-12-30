# syntax=docker/dockerfile:1
#
# Static landing page for swarmshell (swarmshell.dev), served by nginx as a
# NON-ROOT user (nginxinc/nginx-unprivileged: runs as uid 101, listens on 8080).
# Build from the repo root:
#   docker build -f site/Dockerfile --build-arg VERSION=v1.2.3 -t swarmshell-site .
#
# VERSION is baked into the page at build time; the release links themselves are
# GitLab "latest" permalinks, so they stay current even between rebuilds.

# --- notes stage: generate the release-notes data (releases.json) at build time
# from the GitLab tags API. If the build host has no network to gitlab.logle.io,
# fall back to an empty array so the build (and the page's fallback) still work.
FROM alpine:3.20 AS notes
ARG RELEASES_API=https://gitlab.logle.io/api/v4/projects/242/repository/tags?per_page=100
# VERSION is repeated here only to key this layer to the release being built.
# Without it the fetch is one cacheable RUN whose inputs never change, so any
# build with a warm layer cache serves whatever the tag list looked like the
# first time it ran — locally that produced a /releases page that stopped at
# v1.8.1, nine releases behind. CI usually has no such cache, which is exactly
# why it would go unnoticed until the day it does.
ARG VERSION=dev
# The tags are fetched to a file first: in `wget | jq` the exit status is jq's,
# and jq given no input succeeds with no output — a failed fetch then left an
# empty releases.json instead of the [] fallback.
RUN apk add --no-cache wget jq ca-certificates && \
    echo "building release data for ${VERSION}" && \
    ( wget -qO /tmp/tags.json "$RELEASES_API" \
      && jq -e '[ .[] | select(.name|test("^v[0-9]+\\.[0-9]+\\.[0-9]+$")) | { version: .name, date: .commit.created_at, message: (.message // "") } ] | sort_by(.date) | reverse' /tmp/tags.json > /releases.json ) \
    || echo '[]' > /releases.json ; \
    rm -f /tmp/tags.json
# /latest.json is what the client's daily update check asks (F17):
# {"version":"vX.Y.Z"}. The release being built when VERSION is one (deploys
# run on semver tags), else the newest entry of releases.json, else {} —
# which the client takes as "nothing known". Never fails the build.
RUN ( v="" ; \
      if echo "$VERSION" | grep -Eq '^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'; then v="$VERSION"; \
      else v="$(jq -r '.[0].version // empty' /releases.json 2>/dev/null)"; fi ; \
      if [ -n "$v" ]; then jq -cn --arg v "$v" '{version: $v}' > /latest.json; else echo '{}' > /latest.json; fi ) \
    || echo '{}' > /latest.json ; \
    cat /latest.json

# --- search stage: the docs search index (served from /pagefind/, queried by
# docsearch.js in the browser — no search service, nothing leaves the site).
# pagefind is a pinned release binary, checked against the sha256 written
# here (not one downloaded next to it). It indexes the docs only — docs.html
# and docs/*.html — and leaves out the top bar, the docs list, the pager and
# the footer, which every page repeats.
FROM alpine:3.20 AS search
ARG PAGEFIND_VERSION=1.3.0
ARG PAGEFIND_SHA256_X86_64=5dfb56609c2d08058c3be56a1a2d332d8dc50d9a6c74f20b3619eadb53240af3
ARG PAGEFIND_SHA256_AARCH64=0662a9b81a5b40112fc0d99a5aec8a3ac1fcdd7b396bee605f1fbd37c11bc427
RUN apk add --no-cache wget ca-certificates && \
    arch="$(uname -m)" && \
    case "$arch" in \
      x86_64)  sum="$PAGEFIND_SHA256_X86_64" ;; \
      aarch64) sum="$PAGEFIND_SHA256_AARCH64" ;; \
      *) echo "no pagefind checksum for $arch" >&2; exit 1 ;; \
    esac && \
    tgz="pagefind-v${PAGEFIND_VERSION}-${arch}-unknown-linux-musl.tar.gz" && \
    wget -qO "/tmp/$tgz" "https://github.com/CloudCannon/pagefind/releases/download/v${PAGEFIND_VERSION}/$tgz" && \
    echo "$sum  /tmp/$tgz" | sha256sum -c - && \
    tar -xzf "/tmp/$tgz" -C /usr/local/bin pagefind && \
    rm "/tmp/$tgz"
COPY site/docs.html /site/docs.html
COPY site/docs /site/docs
RUN pagefind --site /site --glob "{docs.html,docs/*.html}" --output-path /site/pagefind \
      --exclude-selectors "header.rail" --exclude-selectors ".skip" \
      --exclude-selectors ".docside" --exclude-selectors ".pager" \
      --exclude-selectors "footer" --exclude-selectors ".crumbs" \
      --exclude-selectors ".cursor" --exclude-selectors ".docsearch"

FROM nginxinc/nginx-unprivileged:1.27-alpine

ARG VERSION=dev

# Root only for the build steps; the base image drops back to the nginx user.
USER root
COPY site/nginx.conf /etc/nginx/conf.d/default.conf
# The site is English only; the privacy page also has a German original (datenschutz.html + datenschutz.en.html).
# releases.sample.json is a dev fixture and is deliberately NOT copied.
# Neither is site/demo.gif (828 KB): no page asks for it. It stays in the
# repository because README.md shows it, and it is the sibling the other
# generators are written against -- but the image served nothing with it.
# Each remaining gif travels with a still frame, served to a visitor whose
# browser asks for reduced motion (see the <picture> elements in index.html).
COPY site/index.html site/docs.html site/examples.html site/compare.html site/datenschutz.html site/datenschutz.en.html site/releases.html \
     site/robots.txt site/sitemap.xml site/install.sh \
     site/favicon.svg site/favicon.ico site/apple-touch-icon.png site/og-image.png \
     site/portforward.gif site/ui.gif site/report.gif site/contexts.gif \
     site/portforward.webp site/ui.webp site/report.webp site/contexts.webp \
     site/portforward-still.png site/ui-still.png site/report-still.png site/contexts-still.png \
     site/landing.css site/landing.js site/docs.css site/nav.css site/docsearch.js site/copy.js site/scrollable.js /usr/share/nginx/html/
# Fonts are served from here, not from Google (no third-party request, nothing
# for the privacy page to declare); the OFL texts travel with them.
COPY site/fonts /usr/share/nginx/html/fonts
# The docs, one page per topic (served as /docs/<topic>; docs.html is the index).
COPY site/docs /usr/share/nginx/html/docs
# Build-time-generated release data (same-origin fetch target for releases.html).
COPY --from=notes /releases.json /usr/share/nginx/html/releases.json
# The newest release, for the client's update check (notes stage above).
COPY --from=notes /latest.json /usr/share/nginx/html/latest.json
# The docs search index (search stage above).
COPY --from=search /site/pagefind /usr/share/nginx/html/pagefind
# Every page carries the __VERSION__ placeholder (at least as ?v= on its
# stylesheets: all of them load nav.css, the shared top bar). The sitemap's <lastmod> is the
# build date (UTC): CI builds this image when site/ changes on main and on a
# release, which is when the pages change. BUILD_DATE (YYYY-MM-DD) overrides it
# for a reproducible build.
# nginx.conf caches ?v=<version> requests for a year, but only for a release
# version: "latest" and "dev" name different content from build to build.
ARG BUILD_DATE=
RUN V=__none__ \
 && if echo "$VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then V="$VERSION"; fi \
 && sed -i "s/__IMMUTABLE_V__/$V/" /etc/nginx/conf.d/default.conf
RUN sed -i "s/__VERSION__/${VERSION}/g" /usr/share/nginx/html/index.html /usr/share/nginx/html/docs.html \
      /usr/share/nginx/html/examples.html /usr/share/nginx/html/compare.html \
      /usr/share/nginx/html/releases.html /usr/share/nginx/html/datenschutz.html \
      /usr/share/nginx/html/datenschutz.en.html /usr/share/nginx/html/docs/*.html \
 && LASTMOD="${BUILD_DATE:-$(date -u +%Y-%m-%d)}" \
 && sed -i "s/__LASTMOD__/${LASTMOD}/g" /usr/share/nginx/html/sitemap.xml \
 && chown -R nginx:nginx /usr/share/nginx/html \
 && chown nginx:nginx /etc/nginx/conf.d/default.conf
USER nginx

EXPOSE 8080
# Use 127.0.0.1, NOT localhost: nginx binds IPv4 only (`listen 8080;`), while
# localhost also resolves to ::1, and busybox wget tries ::1 without falling
# back — so `localhost` yields "connection refused" and the check never passes.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null 2>&1 || exit 1
