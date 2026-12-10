FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY proxy.go tunnel.go coordinator.go warp_config.go bind.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /warp-proxy .

FROM alpine:3.21
RUN apk add --no-cache ca-certificates su-exec
COPY --from=build /warp-proxy /usr/local/bin/warp-proxy
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod 755 /usr/local/bin/warp-proxy /usr/local/bin/entrypoint.sh
HEALTHCHECK --interval=20s --timeout=5s --start-period=60s --retries=3 \
  CMD ["/usr/local/bin/warp-proxy", "-healthcheck"]
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
