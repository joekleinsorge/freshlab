# Rollout demo image. Build arguments bake a version and optional faults into
# the binary, so a "bad" release is just another tag for Kargo to discover.
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG VERSION=dev
ARG ERROR_RATE=0
ARG LATENCY_MS=0
ARG NOTE=
ARG COLOR=
ARG LAYOUT=centered
WORKDIR /src
COPY go.mod ./
COPY *.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.defaultErrorRate=${ERROR_RATE} -X main.defaultLatencyMS=${LATENCY_MS} -X 'main.note=${NOTE}' -X 'main.defaultColor=${COLOR}' -X main.defaultLayout=${LAYOUT}" \
      -o /out/rollout-demo .

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
ARG NOTE=
# A label beside the baked-in note lets the portal and registry show what a release says without running it.
LABEL dev.kleinsorge.rollout-demo.note="${NOTE}"
COPY --from=build /out/rollout-demo /rollout-demo
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/rollout-demo"]
