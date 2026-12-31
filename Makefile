.PHONY: check build fmt vet test clean

BIN_DIR := bin
BINARY  := $(BIN_DIR)/synklor

check:
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	go vet ./...
	go test -race ./...

build:
	@mkdir -p $(BIN_DIR)
	go build -o $(BINARY) ./cmd/synklor

fmt:
	gofmt -w .

vet:
	go vet ./...

test:
	go test -race ./...

clean:
	rm -rf $(BIN_DIR)
