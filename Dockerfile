# trixie: gdb 16 resolves a PIE binary whose original path is missing; gdb 13 in bookworm does not.
FROM golang:1.27-trixie
RUN apt-get update && apt-get install -y --no-install-recommends gdb libc6-dbg linux-perf \
	&& rm -rf /var/lib/apt/lists/*
RUN go install github.com/go-delve/delve/cmd/dlv@latest
WORKDIR /src
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X github.com/benkelly/corectx/internal/mcpserver.Version=${VERSION}" \
	-o /usr/local/bin/corectx ./cmd/corectx
