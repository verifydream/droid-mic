.PHONY: build test vet run install clean

BINARY := bin/droid-mic
INSTALL_DIR := $(HOME)/.local/bin

build:
	CGO_ENABLED=0 go build -o $(BINARY) ./cmd/droid-mic

test:
	go test -race -v ./...

vet:
	go vet ./...

run: build
	./$(BINARY)

install: build
	mkdir -p $(INSTALL_DIR)
	install -m 0755 $(BINARY) $(INSTALL_DIR)/droid-mic

clean:
	rm -rf bin/
