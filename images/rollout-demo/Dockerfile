# Rollout demo image. Build arguments bake a version and optional faults into
# the binary, so a "bad" release is just another tag for Kargo to discover.
FROM golang:1.26-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
ARG VERSION=dev
ARG ERROR_RATE=0
ARG LATENCY_MS=0
WORKDIR /src
COPY go.mod ./
COPY *.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.defaultErrorRate=${ERROR_RATE} -X main.defaultLatencyMS=${LATENCY_MS}" \
      -o /out/rollout-demo .

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/rollout-demo /rollout-demo
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/rollout-demo"]
