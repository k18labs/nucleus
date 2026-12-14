# syntax=docker/dockerfile:1.7
FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS build

ARG TARGETOS
ARG TARGETARCH
ARG NUCLEUS_VERSION=dev

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -trimpath -buildvcs=false \
    -ldflags "-X main.version=${NUCLEUS_VERSION}" \
    -o /out/nucleus ./cmd/nucleus \
    && install -d -m 0700 /out/var/lib/nucleus

FROM --platform=$TARGETPLATFORM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG NUCLEUS_VERSION=dev

LABEL org.opencontainers.image.title="nucleus" \
      org.opencontainers.image.description="Self-hosted backend infrastructure platform" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.version="${NUCLEUS_VERSION}" \
      org.opencontainers.image.source="https://github.com/k18labs/nucleus"

COPY --from=build /out/nucleus /usr/local/bin/nucleus
COPY --chown=65532:65532 --from=build /out/var/lib/nucleus /var/lib/nucleus

USER 65532:65532
WORKDIR /var/lib/nucleus
VOLUME ["/var/lib/nucleus"]
EXPOSE 8080 9090
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/nucleus"]
CMD ["serve", "--config", "/var/lib/nucleus/nucleus.toml"]
