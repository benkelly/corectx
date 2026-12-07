.PHONY: build test e2e demo demo-mcp demo-ask demo-down

build:
	go build -o bin/corectx ./cmd/corectx

test:
	go vet ./...
	go test ./...

e2e:
	docker build -t corectx .
	docker run --rm --ulimit core=-1 corectx /src/scripts/e2e

demo:
	scripts/demo

demo-mcp:
	scripts/demo mcp

demo-ask:
	scripts/demo ask

demo-down:
	scripts/demo down
