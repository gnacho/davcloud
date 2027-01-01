# ── Frontend build ──────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM node:22-alpine AS ui
WORKDIR /src
COPY web/package.json web/package-lock.json ./
RUN npm ci --ignore-scripts --no-fund --no-audit
COPY web/ ./
RUN npm run build

# ── Backend build ───────────────────────────────────────────────────────────
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine AS build
# Version metadata as build args, so the binary inside the image reports the
# tag it was built from instead of "dev".
ARG VERSION=dev
ARG COMMIT=unknown
ARG DATE=unknown
# Set by buildx per target; the build stage itself runs on the build platform.
ARG TARGETARCH

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH:?GOARCH would be empty: buildx did not pass TARGETARCH}" go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT} -X main.date=${DATE}" \
      -o /out/davcloud ./cmd/server

# ── Runtime ─────────────────────────────────────────────────────────────────
# The binary is fully static (CGO_ENABLED=0), so the runtime stage needs no
# userland: no shell, no package manager, nothing an attacker could use after
# a file write. Distroless static is pinned by digest because the tag itself
# moves; bump the digest deliberately to pick up its CA bundle.
#
#   gcr.io/distroless/static-debian12:nonroot
#   sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
#
# Time zones are embedded in the binary (cmd/server/tzdata.go), so no tzdata
# variant is needed. The CA bundle is unused today (a DAV server makes no
# outbound TLS calls) but comes with the base.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG VERSION=dev
LABEL org.opencontainers.image.title="davcloud" \
      org.opencontainers.image.description="CalDAV and CardDAV server over a Radicale-compatible data directory" \
      org.opencontainers.image.source="https://github.com/gnacho/davcloud" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
COPY --from=build /out/davcloud /usr/local/bin/davcloud
COPY --from=ui /src/dist /app/ui
ENV DAVCLOUD_ADDR=:5232     DAVCLOUD_DATA=/data
VOLUME /data
EXPOSE 5232
# The base declares 65532; keep 1000 so bind-mounted volumes created with
# --user "$(id -u):$(id -g)" and the documented invocation keep working.
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/davcloud"]
CMD ["-addr", ":5232", "-data-dir", "/data", "-ui-dir", "/app/ui"]
