VERSION ?= dev
BUILD = CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)"
SYSTEMS = linux/amd64 linux/arm64 darwin/arm64 darwin/amd64 windows/amd64 windows/arm64

.PHONY: build dashboard test lint browser release clean

build: dashboard ## the program with the dashboard inside
	$(BUILD) -o bin/ ./cmd/agentgov

dashboard:
	cd web && npm ci --ignore-scripts --no-audit --no-fund && npm run build

test: ## set AGENTGOV_TEST_POSTGRES to a server's URL to test with PostgreSQL as well
	go test -race ./...

lint:
	go vet ./...
	golangci-lint run
	cd web && npm run lint

release: dashboard ## archives for all systems, with checksums
	rm -rf dist && mkdir dist
	set -e; for system in $(SYSTEMS); do \
	  os=$${system%/*} arch=$${system#*/}; \
	  dir=agentgov_$(VERSION)_$${os}_$$arch; mkdir dist/$$dir; \
	  GOOS=$$os GOARCH=$$arch $(BUILD) -o dist/$$dir/ ./cmd/agentgov; \
	  cp LICENSE README.md dist/$$dir/; \
	  if [ $$os = windows ]; then (cd dist && zip -qr $$dir.zip $$dir); else tar -C dist -czf dist/$$dir.tar.gz $$dir; fi; \
	  rm -r dist/$$dir; \
	done
	cd dist && sha256sum * > SHA256SUMS

clean:
	rm -rf bin dist
