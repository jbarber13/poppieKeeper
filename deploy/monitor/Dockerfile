# Poppie monitor (watcher + freeze service), Arbitrum test instance C. Own process, own keys, own state: never the keeper's.
FROM golang:1.26@sha256:5f240956f965ebed294243ca174e775f8357e25d3a7bce8923d69c0909b08f7f AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOTOOLCHAIN=auto
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
ARG VERSION=dev
RUN go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /monitor ./cmd/monitor

FROM gcr.io/distroless/static-debian12:latest@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /monitor /monitor
ENTRYPOINT ["/monitor", "run"]
