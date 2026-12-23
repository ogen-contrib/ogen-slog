.PHONY: test
test:
	go tool ginkgo run -v -r --race -coverprofile=coverage.out -covermode=atomic ./...

.PHONY: fmt
fmt:
	golangci-lint fmt

.PHONY: lint
lint:
	golangci-lint run ./...
