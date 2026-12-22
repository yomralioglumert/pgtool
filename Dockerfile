# Client tools: the newest pg_dump, pg_restore and psql work with every older
# server that pgtool supports. Only they and their libraries are copied, not
# the PostgreSQL server.
FROM postgres:18-alpine AS pgtools
RUN set -eu; mkdir -p /out/usr/local/bin /out/usr/local/lib; \
    for b in pg_dump pg_restore psql; do \
      cp "/usr/local/bin/$b" /out/usr/local/bin/; \
      ldd "/usr/local/bin/$b" | awk '$2 == "=>" { print $3 }'; \
    done | sort -u | while read -r lib; do \
      case "$lib" in */ld-musl-*) ;; *) cp -L "$lib" /out/usr/local/lib/ ;; esac; \
    done

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
# timetzdata: the image has no time zone files, and schedules use TZ.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags timetzdata \
      -ldflags "-s -w -X main.version=$VERSION" -o /pgtool ./cmd/pgtool

FROM alpine:3.23
LABEL org.opencontainers.image.licenses=Apache-2.0
COPY --from=pgtools /out/ /
COPY --from=build /pgtool /usr/local/bin/pgtool
COPY LICENSE /usr/share/licenses/pgtool/LICENSE
RUN pg_dump --version && pg_restore --version && psql --version \
 && addgroup -g 10001 pgtool && adduser -D -H -u 10001 -G pgtool pgtool \
 && mkdir /data && chown pgtool:pgtool /data
ENV PGTOOL_CONFIG=/data/config.json PGTOOL_KEYCHAIN=off HOME=/data
USER 10001:10001
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s CMD wget -qO- http://127.0.0.1:8080/healthz || exit 1
ENTRYPOINT ["pgtool"]
CMD ["serve", "--login", "--addr", "0.0.0.0:8080"]
