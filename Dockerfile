# Reproducible image for the self-hosted Zalo bridge.
# The builder stage runs ./build.sh, which needs go.mod and the bridge
# sources. A packaging-only tree has neither, and this Dockerfile does not
# invent them. There is no published image and no bbctl run integration.
#
# The entrypoint does not call bbctl, does not generate a registration, and
# does not start bbctl proxy.

FROM golang:1-alpine3.24 AS builder

RUN apk add --no-cache git ca-certificates build-base su-exec olm-dev

COPY . /build
WORKDIR /build
RUN ./build.sh

FROM alpine:3.24

ENV UID=1337 \
    GID=1337

RUN apk add --no-cache su-exec ca-certificates olm bash jq curl ffmpeg

COPY --from=builder /build/mautrix-zalo /usr/bin/mautrix-zalo
COPY --from=builder /build/docker-run.sh /docker-run.sh
COPY --from=builder /build/config/network.example.yaml /opt/mautrix-zalo/network.example.yaml
VOLUME /data

CMD ["/docker-run.sh"]
