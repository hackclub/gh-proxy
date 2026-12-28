# syntax=docker/dockerfile:1
FROM dhi.io/bun:1-alpine-dev AS ui
WORKDIR /src
COPY package.json bun.lock ./
RUN bun install --frozen-lockfile
COPY tsconfig.json vite.config.ts ./
COPY frontend ./frontend
RUN bun run build

FROM dhi.io/golang:1-dev AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
COPY --from=ui /src/internal/server/assets ./internal/server/assets
RUN CGO_ENABLED=0 go build -o /src/out/server ./cmd/server && \
    CGO_ENABLED=0 go build -o /src/out/healthcheck ./cmd/healthcheck

FROM dhi.io/static:20261020-alpine
WORKDIR /app
COPY --from=build /src/out/server /app/server
COPY --from=build /src/out/healthcheck /app/healthcheck
EXPOSE 8080
ENV GOGC=200
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/app/healthcheck"]
ENTRYPOINT ["/app/server"]
