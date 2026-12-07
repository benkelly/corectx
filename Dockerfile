FROM golang:1.27-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends gdb libc6-dbg \
	&& rm -rf /var/lib/apt/lists/*
RUN go install github.com/go-delve/delve/cmd/dlv@latest
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -o /usr/local/bin/corectx ./cmd/corectx
