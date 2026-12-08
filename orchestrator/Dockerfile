# Build from the repository root (the orchestrator shares the roomnode Go module):
#   docker build -f orchestrator/Dockerfile -t roomnode-orchestrator .
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# modernc.org/sqlite is pure Go, so the binary is fully static.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/roomnode-orchestrator ./orchestrator/cmd/roomnode-orchestrator \
 && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/roomnode-orchestrator /usr/local/bin/roomnode-orchestrator
COPY --from=build --chown=nonroot:nonroot /out/data /data
ENV ROOMNODE_DATA=/data ROOMNODE_LISTEN=:8443
VOLUME /data
EXPOSE 8443
USER nonroot
ENTRYPOINT ["/usr/local/bin/roomnode-orchestrator"]
