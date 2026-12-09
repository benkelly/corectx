# trixie: gdb 16 resolves a PIE binary whose original path is missing; gdb 13 in bookworm does not.
FROM golang:1.27-trixie
RUN apt-get update && apt-get install -y --no-install-recommends gdb libc6-dbg linux-perf \
	&& rm -rf /var/lib/apt/lists/*
# Pinned: the safety of a Go target depends on the exit prompt of dlv (see L2-3a in
# docs/design.md). Raise the version only with a green make e2e-live.
RUN go install github.com/go-delve/delve/cmd/dlv@v1.27.2
WORKDIR /src
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X github.com/benkelly/corectx/internal/mcpserver.Version=${VERSION}" \
	-o /usr/local/bin/corectx ./cmd/corectx
