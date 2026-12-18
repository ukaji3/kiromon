.DEFAULT_GOAL := build

.PHONY: build

# Build the kiromon command into ./kiromon (same as the manual go build in README).
# Always run go build; its build cache decides what needs recompiling.
build:
	go build -o kiromon ./cmd/kiromon
