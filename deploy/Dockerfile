# Poppie keeper image. Build from the repo root:
#   docker build -f deploy/Dockerfile --build-arg VERSION=$(git describe --always --dirty) .
# Both base images are pinned by digest (golang:1.26, distroless static-debian12).
FROM golang:1.26@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=auto
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /poppie ./cmd/poppie

# Runs as root: Fly mounts the volume root-owned and operator commands over `fly ssh` run as root, and the
# key is in this process's memory under any uid, so a non-root user inside the single-purpose VM adds little.
FROM gcr.io/distroless/static-debian12:latest@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /poppie /poppie
ENTRYPOINT ["/poppie", "run"]
