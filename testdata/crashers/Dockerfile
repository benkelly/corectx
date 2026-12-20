FROM mirror.gcr.io/library/golang:1.27-bookworm AS build
COPY . /src/testdata/crashers
RUN gcc -g -O0 -pthread -o /uaf /src/testdata/crashers/uaf/uaf.c
RUN cd /src/testdata/crashers/deadlock && go build -o /deadlock main.go
RUN gcc -g -O0 -o /spin /src/testdata/crashers/spin/spin.c
RUN cd /src/testdata/crashers/serve && go build -o /serve main.go
RUN cd /src/testdata/crashers/hold && go build -o /hold main.go

FROM mirror.gcr.io/library/debian:bookworm-slim
COPY --from=build /uaf /deadlock /spin /serve /hold /usr/local/bin/
