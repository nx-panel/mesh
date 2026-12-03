# Base images by digest, so a bump changes the tag and the digest together.
# The two Alpine packages below come from its repository at build time, so
# the image is pinned to these bases, not reproducible to the byte.
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mesh .

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk add --no-cache ca-certificates tzdata && adduser -D -H -u 10001 mesh && mkdir /data && chown mesh /data
COPY --from=build /out/mesh /usr/local/bin/mesh
COPY THIRD_PARTY_LICENSES LICENSE /usr/share/doc/nx-mesh/
USER mesh
ENV NX_DATA_DIR=/data
# With HTTPS on, the port serves it; acme-http answers the CA on :8080,
# which compose publishes from port 80.
ENV NX_HTTP_LISTEN=:8080
VOLUME /data
EXPOSE 8098 8080 3478/udp
LABEL org.opencontainers.image.source="https://github.com/nx-panel/mesh" \
      org.opencontainers.image.title="NX Mesh" \
      org.opencontainers.image.licenses="GPL-3.0-only"
ENTRYPOINT ["/usr/local/bin/mesh"]
