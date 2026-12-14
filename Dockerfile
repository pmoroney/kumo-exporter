FROM golang:1.25-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/kumo-exporter ./cmd/kumo-exporter

FROM alpine:3.21

RUN apk add --no-cache ca-certificates && adduser -D -H -u 10001 kumo
COPY --from=builder /out/kumo-exporter /usr/local/bin/kumo-exporter

USER kumo
EXPOSE 9555

ENTRYPOINT ["/usr/local/bin/kumo-exporter"]
