# Built on QuenchWorks images: the go toolchain and the static base, both pinned by digest (Dependabot bumps them).
# The published ghcr.io/quenchworks/images/unoom is built from source by quenchworks/images and CVE-gated.
# The go image has no shell, so every RUN is exec form; the version reaches the linker through GOFLAGS.
# The build stage runs on the build host and cross-compiles, so multi-arch builds need no emulation.
FROM --platform=$BUILDPLATFORM ghcr.io/quenchworks/images/go:1.27.5@sha256:ee36b73de5024f3f64168201881e6194614e3f55d49a7f5d58540310a3d6d658 AS build
ARG VERSION=dev TARGETOS TARGETARCH
ENV CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    GOFLAGS="-buildvcs=false -trimpath '-ldflags=-s -w -X=github.com/quenchworks/unoom/src/internal/cli.Version=${VERSION}'"
WORKDIR /home/nonroot/unoom
COPY go.mod go.sum ./
RUN ["go", "mod", "download"]
COPY src/ ./src/
RUN ["go", "build", "-o", "/tmp/unoom", "./src/cmd/unoom"]

FROM ghcr.io/quenchworks/images/static:latest@sha256:c01e0d7074270e519f87bd6a866ae9a5a2d24ed19017efe59bf585e44894b8a1
COPY --from=build /tmp/unoom /usr/bin/unoom
USER 1001:1001
ENTRYPOINT ["/usr/bin/unoom"]
