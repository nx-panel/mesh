# Base images by their exact version. The two Alpine packages below come
# from its repository at build time.
FROM golang:1.27.4-alpine3.24 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/mesh .

FROM alpine:3.24.4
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
