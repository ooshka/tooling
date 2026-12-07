BIN_DIR ?= $(HOME)/.local/bin
TOOLS := $(notdir $(wildcard cmd/*))

.PHONY: build test install

build:
	@for t in $(TOOLS); do echo "go build -o bin/$$t ./cmd/$$t"; go build -o bin/$$t ./cmd/$$t || exit 1; done

test:
	go vet ./...
	go test ./...

# Link each tool to the rebuilding shim; idempotent.
install:
	@mkdir -p $(BIN_DIR)
	@for t in $(TOOLS); do ln -sfn $(CURDIR)/scripts/shim $(BIN_DIR)/$$t; echo "linked $(BIN_DIR)/$$t -> scripts/shim"; done
