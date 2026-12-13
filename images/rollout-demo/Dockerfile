# Rollout demo image. Build arguments bake a version and optional faults into
# the binary, so a "bad" release is just another tag for Kargo to discover.
FROM golang:1.26-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
ARG VERSION=dev
ARG ERROR_RATE=0
ARG LATENCY_MS=0
WORKDIR /src
COPY go.mod ./
COPY *.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.defaultErrorRate=${ERROR_RATE} -X main.defaultLatencyMS=${LATENCY_MS}" \
      -o /out/rollout-demo .

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/rollout-demo /rollout-demo
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/rollout-demo"]
