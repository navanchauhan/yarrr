# Multi-stage zero-CGo build for Yarrr
FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/yarrr ./cmd/yarrr

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata
COPY --from=builder /out/yarrr /usr/local/bin/yarrr
WORKDIR /data
EXPOSE 8787
ENTRYPOINT ["/usr/local/bin/yarrr"]
CMD ["serve", "--config", "/data/config.json"]
