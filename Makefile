VERSION ?= dev
# The server runs where Docker or Podman does: Linux (WSL too) and macOS.
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

.PHONY: test build dist examples release

test:
	go vet ./...
	go test ./...

build:
	go build -trimpath -ldflags "-X main.version=$(VERSION)" -o build/codeflower-gardener ./cmd/codeflower-gardener

# The release's downloads: one binary per system, named for it, and their sums.
dist:
	rm -rf build/dist
	mkdir -p build/dist
	for platform in $(PLATFORMS); do \
	  os=$${platform%/*}; arch=$${platform#*/}; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-X main.version=$(VERSION)" \
	    -o build/dist/codeflower-gardener-$(VERSION)-$$os-$$arch ./cmd/codeflower-gardener || exit 1; \
	done
	cd build/dist && sha256sum codeflower-gardener-* > SHA256SUMS

# The example configs must stay valid.
examples:
	for file in examples/*/.github/codeflower-gardener.yml; do \
	  go run ./cmd/codeflower-gardener validate --repo example/repo $$file >/dev/null || exit 1; \
	done

# Tags a release; push the tag to build and publish it.
release:
	@case "$(VERSION)" in v*.*.*) ;; *) echo "make release VERSION=vX.Y.Z"; exit 1 ;; esac
	@test -z "$$(git status --porcelain)" || { echo "commit your changes first"; exit 1; }
	git tag -a "$(VERSION)" -m "$(VERSION)"
	@echo "Now: git push origin $(VERSION)"
