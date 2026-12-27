.PHONY: check check-privacy fmt vet build test test-go test-ext

GO ?= go
NODE ?= node

check: check-privacy fmt vet build test-go test-ext

check-privacy:
	bash scripts/check-privacy.sh

fmt:
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Files need gofmt:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

vet:
	CGO_ENABLED=0 $(GO) vet ./...

build:
	CGO_ENABLED=0 $(GO) build ./...

test: test-go test-ext

test-go:
	CGO_ENABLED=0 $(GO) test ./...
	$(GO) test -race ./...

test-ext:
	$(NODE) --test extension/test/*.test.mjs
