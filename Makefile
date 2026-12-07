.PHONY: build test e2e

build:
	go build -o bin/corectx ./cmd/corectx

test:
	go vet ./...
	go test ./...

e2e:
	docker build -t corectx .
	docker run --rm --ulimit core=-1 corectx /src/scripts/e2e
