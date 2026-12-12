VERSION ?= dev
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64

.PHONY: test build dist examples versions release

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
	  os=$${platform%/*}; arch=$${platform#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "-X main.version=$(VERSION)" \
	    -o build/dist/codeflower-gardener-$(VERSION)-$$os-$$arch$$ext ./cmd/codeflower-gardener || exit 1; \
	done
	cd build/dist && sha256sum codeflower-gardener-* > SHA256SUMS

# The example configs must stay valid.
examples:
	for file in examples/*/.github/codeflower-gardener.yml; do \
	  go run ./cmd/codeflower-gardener validate --repo example/repo $$file >/dev/null || exit 1; \
	done

# The reusable workflow's GARDENER_VERSION names a release; with
# VERSION=vX.Y.Z, that one.
versions:
	@grep -Eq '^  GARDENER_VERSION: v[0-9]+\.[0-9]+\.[0-9]+$$' .github/workflows/gardener.yml || { echo "GARDENER_VERSION is not set in .github/workflows/gardener.yml"; exit 1; }
	@if [ "$(VERSION)" != dev ]; then \
	  grep -q '^  GARDENER_VERSION: $(VERSION)$$' .github/workflows/gardener.yml || { echo "GARDENER_VERSION in .github/workflows/gardener.yml is not $(VERSION): run make release VERSION=$(VERSION)"; exit 1; }; \
	fi

# Sets GARDENER_VERSION, commits and tags; push main and the tag to release.
release:
	@case "$(VERSION)" in v*.*.*) ;; *) echo "make release VERSION=vX.Y.Z"; exit 1 ;; esac
	sed -i.bak -E 's/^  GARDENER_VERSION: .*/  GARDENER_VERSION: $(VERSION)/' .github/workflows/gardener.yml
	rm .github/workflows/gardener.yml.bak
	git add .github/workflows/gardener.yml
	git commit -m "Release $(VERSION)"
	git tag -a "$(VERSION)" -m "$(VERSION)"
	@echo "Now: git push origin main $(VERSION)"
