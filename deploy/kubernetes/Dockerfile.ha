FROM golang:1.26-bookworm AS builder

WORKDIR /app

RUN apt-get update && apt-get install -y --no-install-recommends build-essential git util-linux && rm -rf /var/lib/apt/lists/*

COPY go.mod go.sum ./

RUN go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ARG BUILD_DATE=unknown

RUN CGO_ENABLED=1 GOOS=linux ./scripts/go-limited.sh build -buildvcs=false -ldflags="-s -w -X 'main.Version=${VERSION}' -X 'main.Commit=${COMMIT}' -X 'main.BuildDate=${BUILD_DATE}'" -o ./CLIProxyAPI ./cmd/server/

WORKDIR /app/ha
RUN CGO_ENABLED=0 GOOS=linux ../scripts/go-limited.sh build -buildvcs=false -ldflags="-s -w" -o /app/cliproxy-ha-agent ./cmd/cliproxy-ha-agent/

FROM debian:bookworm

RUN apt-get update && apt-get install -y --no-install-recommends tzdata ca-certificates && rm -rf /var/lib/apt/lists/*

ENV TZ=Asia/Shanghai
RUN cp /usr/share/zoneinfo/${TZ} /etc/localtime && echo "${TZ}" > /etc/timezone \
    && groupadd --gid 10001 cliproxy && useradd --uid 10001 --gid 10001 --create-home cliproxy \
    && install -d -o 10001 -g 10001 /CLIProxyAPI

COPY --from=builder /app/CLIProxyAPI /CLIProxyAPI/CLIProxyAPI
COPY --from=builder /app/cliproxy-ha-agent /usr/local/bin/cliproxy-ha-agent
COPY config.example.yaml /CLIProxyAPI/config.example.yaml

WORKDIR /CLIProxyAPI
USER 10001:10001
EXPOSE 8317
CMD ["/CLIProxyAPI/CLIProxyAPI", "--config", "/CLIProxyAPI/config.yaml"]
