.PHONY: build test install

build:
	go build -o bin/revai ./cmd/revai

test:
	go vet ./...
	go test ./...

install:
	go install ./cmd/revai
