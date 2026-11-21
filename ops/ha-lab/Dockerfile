FROM golang:1.26-bookworm AS go-base
WORKDIR /app
COPY scripts/go-limited.sh ./scripts/go-limited.sh
ENV CGO_ENABLED=0 GOOS=linux

FROM go-base AS fake-build
COPY ops/ha-lab/fakeprovider ./fakeprovider
WORKDIR /app/fakeprovider
RUN ../scripts/go-limited.sh build -buildvcs=false -trimpath -ldflags="-s -w" -o /out/fakeprovider .

FROM go-base AS forwarder-build
COPY ops/ha-lab/forwarder ./forwarder
WORKDIR /app/forwarder
RUN ../scripts/go-limited.sh build -buildvcs=false -trimpath -ldflags="-s -w" -o /out/cliproxy-failover .

FROM busybox:1.37 AS fake-only
COPY --from=fake-build /out/fakeprovider /usr/local/bin/fakeprovider
USER 10001:10001
EXPOSE 8080
CMD ["/usr/local/bin/fakeprovider", "--listen", ":8080"]

FROM fake-only AS tools
COPY --from=forwarder-build /out/cliproxy-failover /usr/local/bin/cliproxy-failover
