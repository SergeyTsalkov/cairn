TEST_DSN ?= postgres:///logserver_test?host=/tmp

.PHONY: build test vet

build:
	go build -o bin/ ./cmd/...

vet:
	go vet ./...

# DB tests wipe the database named by TEST_DSN; its name must end in _test.
test:
	LOGSERVER_TEST_DSN="$(TEST_DSN)" go test -p 1 ./...
