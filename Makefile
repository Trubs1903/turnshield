BINARY ?= turnshield
LDFLAGS ?= -s -w

.PHONY: build transport test race run check fmt clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/turnshield

transport:
	cd cmd/ts-transport && cargo build --release --offline
	cp cmd/ts-transport/target/release/ts-transport ./ts-transport.new
	mv ./ts-transport.new ./ts-transport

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
	rm -f $(BINARY) ts-transport
