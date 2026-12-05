# Build both server binaries once; pick the image with --target agent|hub.
# The eBPF object is pre-generated and committed (make bpf), so no clang is needed here.
ARG GO_VERSION=1.27
FROM --platform=$BUILDPLATFORM golang:${GO_VERSION} AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/heron-agent ./cmd/heron-agent \
 && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/heron-hub ./cmd/heron-hub

# Agent needs root + BPF capabilities (granted in the DaemonSet).
FROM gcr.io/distroless/static-debian12 AS agent
COPY --from=build /out/heron-agent /heron-agent
ENTRYPOINT ["/heron-agent"]

FROM gcr.io/distroless/static-debian12:nonroot AS hub
COPY --from=build /out/heron-hub /heron-hub
ENTRYPOINT ["/heron-hub"]
