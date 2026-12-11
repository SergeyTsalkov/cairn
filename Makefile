TEST_DSN ?= postgres:///cairn_test?host=/tmp

.PHONY: build test vet

build:
	go build -o bin/ ./cmd/...

vet:
	go vet ./...

# DB tests wipe the database named by TEST_DSN; its name must end in _test.
test:
	CAIRN_TEST_DSN="$(TEST_DSN)" go test -p 1 ./...
