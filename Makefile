.PHONY: build test vet fmt-check ci

build:
	CGO_ENABLED=0 go build -trimpath -o newsagent ./cmd/newsagent

test:
	go test -race ./...

vet:
	go vet ./...

fmt-check:
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }

# What CI runs (al-maisan/ci go-ci.yml).
ci: fmt-check vet test build
