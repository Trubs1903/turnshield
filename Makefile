BINARY ?= turnshield
LDFLAGS ?= -s -w

.PHONY: build test race run check fmt clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/turnshield

test:
	go test ./...

race:
	go test -race ./...

check: build
	./$(BINARY) -config config.json -check

run: build
	./$(BINARY) -config config.json

fmt:
	gofmt -w ./cmd ./internal

clean:
	rm -f $(BINARY)
