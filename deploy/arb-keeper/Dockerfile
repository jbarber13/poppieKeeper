# Demo keeper for Arbitrum test instance C (POP-104), as a Fly Machine. Dev/test only.
# Build context: the oracleSystem repo root (fly deploy --dockerfile deploy/arb-keeper/Dockerfile).
FROM golang:1.25-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./cmd/kms-emu ./cmd/vendor-emu ./cmd/pushv2-emu ./deploy/arb-keeper/statusd

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/ /usr/local/bin/
COPY deploy/arb-keeper/run.sh /usr/local/bin/run.sh
COPY deploy/arb-keeper/arbitrum-c.json /etc/poppie/arbitrum-c.json
ENV STATE_DIR=/data
CMD ["/usr/local/bin/run.sh"]
