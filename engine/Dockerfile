FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X barq/engine/internal/api.Version=${VERSION}" \
      -o /out/barq-engine ./cmd/barq

FROM alpine:3.20
RUN addgroup -S barq && adduser -S -G barq -H -s /sbin/nologin barq \
 && mkdir -p /run/barq /var/cache/barq /etc/barq /var/log/barq \
 && chown barq:barq /run/barq /var/cache/barq /etc/barq /var/log/barq
COPY --from=build /out/barq-engine /usr/local/bin/barq-engine
USER barq
ENTRYPOINT ["/usr/local/bin/barq-engine"]
