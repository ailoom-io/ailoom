# Multi-stage pure-Go build (CGO_ENABLED=0) for AILoom Hub & Agent.
# Usage:
#   docker build --target hub   -t ailoom-hub:latest .
#   docker build --target agent -t ailoom-agent:latest .

FROM golang:1.25-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/ailoom-hub ./cmd/ailoom-hub && \
    CGO_ENABLED=0 go build -ldflags="-s -w" -o /out/ailoom-agent ./cmd/ailoom-agent

FROM alpine:3.21 AS hub
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /opt/ailoom
COPY --from=builder /out/ailoom-hub /opt/ailoom/ailoom-hub
COPY configs/hub.example.json /opt/ailoom/configs/hub.example.json
RUN mkdir -p /opt/ailoom/configs /opt/ailoom/certs /opt/ailoom/data /opt/ailoom/logs
EXPOSE 9443 9800
ENTRYPOINT ["/opt/ailoom/ailoom-hub"]
CMD ["-config", "/opt/ailoom/configs/hub.json"]

FROM alpine:3.21 AS agent
RUN apk add --no-cache ca-certificates tzdata
WORKDIR /opt/ailoom
COPY --from=builder /out/ailoom-agent /opt/ailoom/ailoom-agent
COPY configs/agent.example.json /opt/ailoom/configs/agent.example.json
RUN mkdir -p /opt/ailoom/configs /opt/ailoom/certs /opt/ailoom/logs /opt/ailoom/models
ENTRYPOINT ["/opt/ailoom/ailoom-agent"]
CMD ["-config", "/opt/ailoom/configs/agent.json"]
