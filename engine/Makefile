VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X barq/engine/internal/api.Version=$(VERSION)

.PHONY: test test-redis vet build cover

# اختبارات redisfs تحتاج Redis مؤقتًا يُمسح: make test-redis يشغّله على 127.0.0.1:16379
test:
	go test -race ./...

TEST_REDIS := barq-test-redis
test-redis:
	@docker inspect $(TEST_REDIS) >/dev/null 2>&1 || docker run -d --rm --name $(TEST_REDIS) \
		-p 127.0.0.1:16379:6379 redis:7-alpine redis-server --save '' --appendonly no >/dev/null
	BARQ_TEST_REDIS=redis://127.0.0.1:16379/0 go test -race -cover ./...

vet:
	go vet ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/barq-engine ./cmd/barq

cover:
	go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out | tail -1
