# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:26-alpine@sha256:5f34ae846dc28d3666d2929d94301a3cf79ca946c36f467525ee869dfb171e33 AS dashboard
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --ignore-scripts --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS program
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY web/embed.go web/
COPY --from=dashboard /src/web/dist web/dist
ARG TARGETOS TARGETARCH VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/ ./cmd/agentgov \
    && mkdir /out/writable && mkdir -m 700 /out/writable/data && mkdir -m 1777 /out/writable/tmp

# The program needs nothing else, so there is no shell for an attacker to use.
FROM scratch
COPY --from=program /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=program /out/agentgov /usr/local/bin/
COPY --from=program --chown=65532:65532 /out/writable/ /
USER 65532:65532
WORKDIR /data
VOLUME /data
ENV AGENTGOV_CONFIG=/etc/agentgov/agentgov.yaml \
    AGENTGOV_DATABASE=sqlite:/data/agentgov.db \
    AGENTGOV_KEY_FILE=/data/master.key \
    AGENTGOV_GATEWAY_LISTEN=:8080 \
    AGENTGOV_ADMIN_LISTEN=:8081
EXPOSE 8080 8081
HEALTHCHECK --interval=15s --timeout=6s --start-period=30s --start-interval=1s CMD ["agentgov", "health"]
ENTRYPOINT ["agentgov"]
CMD ["serve"]
