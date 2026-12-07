FROM golang:1.27-bookworm AS build
COPY . /src/testdata/crashers
RUN gcc -g -O0 -pthread -o /uaf /src/testdata/crashers/uaf/uaf.c
RUN cd /src/testdata/crashers/deadlock && go build -o /deadlock main.go

FROM debian:bookworm-slim
COPY --from=build /uaf /deadlock /usr/local/bin/
