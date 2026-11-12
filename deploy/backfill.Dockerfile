# syntax=docker/dockerfile:1
ARG GO_IMAGE=golang:1.27-bookworm
ARG RUNTIME_IMAGE=debian:bookworm-slim

FROM ${GO_IMAGE} AS tab-build
WORKDIR /src
RUN curl --fail --location --output /tmp/tab.tar.gz \
      https://tangled.org/pds.dad/tab/archive/7ede8e692a46f63bdbc5ee8e35666d5c5ac90eec.tar.gz \
    && echo "4a708bdfbd40bd33ce54a7bfca1bfdaa90f3e4631630db58500a9c95d5a1c67c  /tmp/tab.tar.gz" | sha256sum --check \
    && tar -xzf /tmp/tab.tar.gz --strip-components=1 -C /src \
    && rm /tmp/tab.tar.gz
RUN CGO_ENABLED=1 go build -trimpath -tags timetzdata -ldflags="-s -w" -o /out/tab ./cmd/tab

FROM ${GO_IMAGE} AS index-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/arabica-index ./cmd/arabica-index

FROM ${RUNTIME_IMAGE} AS runtime
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 backfill \
    && useradd --uid 10001 --gid 10001 --home-dir /data --no-create-home backfill \
    && mkdir /data && chown 10001:10001 /data
COPY --chmod=0555 deploy/backfill-entrypoint.sh /usr/local/bin/backfill-entrypoint
WORKDIR /data
USER 10001:10001
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/backfill-entrypoint"]

FROM runtime AS tab
COPY --from=tab-build /out/tab /usr/local/bin/tab
CMD ["tab", "run", "--bind", "127.0.0.1:2480", "--db-url", "sqlite:///data/tab.db", "--ident-cache-size", "10000"]

FROM runtime AS index
COPY --from=index-build /out/arabica-index /usr/local/bin/arabica-index
CMD ["arabica-index"]
