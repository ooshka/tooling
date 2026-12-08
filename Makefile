BIN_DIR ?= $(HOME)/.local/bin
SKILLS_DIR ?= $(HOME)/.claude/skills
TOOLS := $(notdir $(wildcard cmd/*))
SKILLS := $(notdir $(wildcard skills/*))

.PHONY: build test install

build:
	@for t in $(TOOLS); do echo "go build -o bin/$$t ./cmd/$$t"; go build -o bin/$$t ./cmd/$$t || exit 1; done

test:
	go vet ./...
	go test ./...

# Link each tool to the rebuilding shim and each skill into the agent skill dir.
# Idempotent; a real (non-symlink) directory at a skill's target is left alone.
install:
	@mkdir -p $(BIN_DIR) $(SKILLS_DIR)
	@for t in $(TOOLS); do ln -sfn $(CURDIR)/scripts/shim $(BIN_DIR)/$$t; echo "linked $(BIN_DIR)/$$t -> scripts/shim"; done
	@for s in $(SKILLS); do \
	  if [ -e $(SKILLS_DIR)/$$s ] && [ ! -L $(SKILLS_DIR)/$$s ]; then echo "skip $(SKILLS_DIR)/$$s: exists and is not a symlink"; continue; fi; \
	  ln -sfn $(CURDIR)/skills/$$s $(SKILLS_DIR)/$$s; echo "linked $(SKILLS_DIR)/$$s -> skills/$$s"; \
	done
