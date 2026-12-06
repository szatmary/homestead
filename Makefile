BUF = github.com/bufbuild/buf/cmd/buf@v1.75.0

.PHONY: gen web build test e2e cross remote-test

gen:
	go run $(BUF) generate

web:
	cd web && npm ci && npm run build

build: gen web
	CGO_ENABLED=0 go build -o bin/homestead ./cmd/homestead

test:
	go test ./...

# Run the web page end to end against real daemons (web/playwright.config.ts).
# The first run needs Playwright's browsers: cd web && npx playwright install chromium webkit
e2e: build
	cd web && npx playwright test

cross: web
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/homestead-linux-arm64 ./cmd/homestead
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/homestead-linux-amd64 ./cmd/homestead
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o bin/homestead-darwin-arm64 ./cmd/homestead

# Run the test suite on a Linux machine over SSH: make remote-test HOST=<ssh host> [ARCH=amd64]
remote-test:
	@test -n "$(HOST)" || { echo "usage: make remote-test HOST=<ssh host> [ARCH=arm64|amd64]" >&2; exit 2; }
	scripts/remote-test.sh $(HOST) $(or $(ARCH),arm64)
