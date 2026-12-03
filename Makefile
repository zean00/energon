BINARY := energon
RELAY  := eybond-relay
LDFLAGS := -s -w

.PHONY: build build-linux-amd64 build-linux-arm64 build-linux-arm \
        relay relay-linux-amd64 relay-linux-arm64 relay-linux-arm \
        build-pi64 build-pi32 test test-js run-mock clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) ./cmd/energon

build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY)-linux-amd64 ./cmd/energon

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY)-linux-arm64 ./cmd/energon

build-linux-arm:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY)-linux-armv7 ./cmd/energon

relay:
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(RELAY) ./cmd/eybond-relay

relay-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(RELAY)-linux-amd64 ./cmd/eybond-relay

relay-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="$(LDFLAGS)" -o $(RELAY)-linux-arm64 ./cmd/eybond-relay

relay-linux-arm:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags="$(LDFLAGS)" -o $(RELAY)-linux-armv7 ./cmd/eybond-relay

build-pi64: build-linux-arm64 relay-linux-arm64

build-pi32: build-linux-arm relay-linux-arm

test:
	go test -race -count=1 ./...

test-js:
	node web/test_frontend.js

run-mock: build
	./$(BINARY) --config examples/mock-demo.json --data-dir /tmp/energon-demo

clean:
	rm -f $(BINARY) $(BINARY)-linux-* $(RELAY) $(RELAY)-linux-*
