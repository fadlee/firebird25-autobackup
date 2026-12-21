# syntax=docker/dockerfile:1
#
# Adds fbbackup (scheduled backups with a web UI) to the SuperClassic
# ghcr.io/fadlee/firebird25:v2.5.9-sc image without changing how Firebird is set
# up: its original entrypoint still does everything (SYSDBA, database creation,
# fbguard), then runs it as the firebird user.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/fbbackup/ cmd/fbbackup/
COPY internal/ internal/
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags="-s -w" -o /out/fbbackup ./cmd/fbbackup

FROM ghcr.io/fadlee/firebird25:v2.5.9-sc

USER root

# The base image has no CA certificates; S3 and webhooks need them for TLS.
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=builder /out/fbbackup /usr/local/bin/fbbackup
COPY docker-entrypoint-wrapper.sh /usr/local/bin/docker-entrypoint-wrapper.sh
RUN chmod +x /usr/local/bin/fbbackup /usr/local/bin/docker-entrypoint-wrapper.sh \
    # Inside the existing /firebird volume, so no extra volume is needed.
    && mkdir -p /firebird/backups

EXPOSE 80

# Declaring ENTRYPOINT clears the CMD inherited from the base image, and the
# upstream entrypoint ends with `fbkill; $@`: without CMD fbguard would not be
# started again in the foreground.
ENTRYPOINT ["/usr/local/bin/docker-entrypoint-wrapper.sh"]
CMD ["/usr/local/firebird/bin/fbguard"]
