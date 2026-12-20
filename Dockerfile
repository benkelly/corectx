# trixie: gdb 16 resolves a PIE binary whose original path is missing; gdb 13 in bookworm does not.
FROM mirror.gcr.io/library/golang:1.27-trixie
# The loop retries update and install together. apt-get update exits 0 when a fetch fails,
# and only the install then fails. Downloads retry 4 times, with 5, 10, and 15 s between.
RUN for i in 1 2 3 4; do apt-get update \
	&& apt-get install -y --no-install-recommends gdb libc6-dbg linux-perf && break; \
	[ "$i" = 4 ] && exit 1; echo "apt-get failed, attempt $i of 4"; sleep $((i * 5)); done \
	&& rm -rf /var/lib/apt/lists/*
# Pinned: the safety of a Go target depends on the exit prompt of dlv (see L2-3a in
# docs/design.md). Raise the version only with a green make e2e-live.
# Downloads retry 4 times, with 5, 10, and 15 s between, so a short fault of the module
# proxy does not fail the build.
RUN for i in 1 2 3 4; do go install github.com/go-delve/delve/cmd/dlv@v1.27.2 && break; \
	[ "$i" = 4 ] && exit 1; echo "go install failed, attempt $i of 4"; sleep $((i * 5)); done
WORKDIR /src
# The modules in their own layer: a change of the code does not download them again.
COPY go.mod go.sum ./
RUN for i in 1 2 3 4; do go mod download && break; \
	[ "$i" = 4 ] && exit 1; echo "go mod download failed, attempt $i of 4"; sleep $((i * 5)); done
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -ldflags "-X github.com/benkelly/corectx/internal/mcpserver.Version=${VERSION}" \
	-o /usr/local/bin/corectx ./cmd/corectx
