BUF = github.com/bufbuild/buf/cmd/buf@v1.75.0

.PHONY: gen breaking web build test e2e cross release remote-test

gen:
	go run $(BUF) generate

# Compare proto/ with the tag of the oldest release this build shares a cluster
# with (records.OldestRelease): a change that release could not read fails
# (docs/compatibility.md). git-common-dir is the repository's own folder, from
# a worktree too.
OLDEST_RELEASE = $(shell sed -n 's/^const OldestRelease = "\(.*\)"$$/\1/p' internal/records/level.go)
breaking:
	@test -n "$(OLDEST_RELEASE)" || { echo "internal/records/level.go names no OldestRelease" >&2; exit 1; }
	go run $(BUF) breaking --against '$(shell git rev-parse --git-common-dir)#tag=$(OLDEST_RELEASE)'

web:
	cd web && npm ci && npm run build

# Both binaries, homestead and homestead-fix, side by side: homestead install
# takes homestead-fix from the folder of the homestead binary.
build: gen web
	CGO_ENABLED=0 go build -o bin/ ./cmd/...

test:
	go test ./...
	cd third_party/dnssd && go test ./...

# Run the web page end to end against real daemons (web/playwright.config.ts).
# The first run needs Playwright's browsers: cd web && npx playwright install chromium webkit
e2e: build
	cd web && npx playwright test

# The systems a release is built for, as OS-ARCH: a Mac's needs the Linux one of
# its CPU beside it.
SYSTEMS = linux-arm64 linux-amd64 darwin-arm64 darwin-amd64

# Every program for each system, in a folder of its own: bin/OS-ARCH. A Mac's
# holds homestead-linux too, the Linux build for its CPU, which runs the
# cluster's services in Podman's Linux VM. The programs name no folder of the
# machine that built them (-trimpath).
cross: web
	set -e; for system in $(SYSTEMS); do \
		CGO_ENABLED=0 GOOS=$${system%-*} GOARCH=$${system#*-} go build -trimpath -o bin/$$system/ ./cmd/...; \
	done
	set -e; for arch in $(patsubst darwin-%,%,$(filter darwin-%,$(SYSTEMS))); do \
		cp bin/linux-$$arch/homestead bin/darwin-$$arch/homestead-linux; \
	done

# A release's files, in bin/release: an archive of each system's programs and
# the licenses, the archives' checksums, the installer, set to download from
# RELEASE_URL, and the manifest, release.json, which
# scripts/publish-release.sh signs. With no key in internal/release/keys.go to
# check that signature with, it fails. The archives name no account of the
# machine that made them, and hold none of a Mac's own attributes.
release: cross
	@test -n "$(RELEASE_URL)" || { echo "usage: make release RELEASE_URL=<where its files will be>" >&2; exit 2; }
	mkdir -p bin/release bin/licenses
	cp LICENSE bin/licenses/
	scripts/third-party-licenses.sh $(SYSTEMS) > bin/licenses/THIRD_PARTY_LICENSES
	set -e; for system in $(SYSTEMS); do \
		COPYFILE_DISABLE=1 tar --numeric-owner --no-xattrs -czf bin/release/homestead-$$system.tar.gz \
			-C $(CURDIR)/bin/$$system $$(ls bin/$$system) -C $(CURDIR)/bin/licenses LICENSE THIRD_PARTY_LICENSES; \
	done
	cd bin/release && shasum -a 256 $(SYSTEMS:%=homestead-%.tar.gz) > SHA256SUMS
	sed 's|^release_url=$$|release_url=$(RELEASE_URL)|' install.sh > bin/release/install.sh
	grep -qxF 'release_url=$(RELEASE_URL)' bin/release/install.sh
	go run ./scripts/sign-release manifest bin/release

# Run the test suite on a Linux machine over SSH: make remote-test HOST=<ssh host> [ARCH=amd64]
remote-test:
	@test -n "$(HOST)" || { echo "usage: make remote-test HOST=<ssh host> [ARCH=arm64|amd64]" >&2; exit 2; }
	scripts/remote-test.sh $(HOST) $(or $(ARCH),arm64)
