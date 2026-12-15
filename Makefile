APP := camerasplit
VERSION := 1.5.4
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build build-linux-amd64 test test-race lint clean run

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/$(APP) ./cmd/camerasplit

build-linux-amd64:
	@mkdir -p bin
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="$(LDFLAGS)" -o bin/$(APP)-linux-amd64 ./cmd/camerasplit

test:
	go test -v ./...

test-race:
	go test -race -count=1 ./...

vet:
	go vet ./...

clean:
	rm -rf bin/ coverage.out
