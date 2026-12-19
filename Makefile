BIN := bin/google-workspace

WEB_SRC := $(wildcard webapp/src/*) webapp/index.html webapp/package.json webapp/package-lock.json webapp/vite.config.ts webapp/tsconfig.json

.PHONY: build test lint clean webapp setup-linux

build: $(BIN)

# The binary embeds webapp/dist, so build the page first.
$(BIN): go.mod go.sum $(shell find . -name '*.go' -not -path './webapp/node_modules/*') webapp/dist/index.html
	go build -o $(BIN) ./cmd/module

module.tar.gz: $(BIN) meta.json
	tar czf module.tar.gz $(BIN) meta.json webapp/dist

# The Google accounts page (TypeScript, Viam TypeScript SDK). Needs Node.js.
webapp: webapp/dist/index.html

webapp/dist/index.html: webapp/node_modules $(WEB_SRC)
	cd webapp && npm run build
	touch webapp/dist/.gitkeep

webapp/node_modules: webapp/package.json webapp/package-lock.json
	cd webapp && npm ci
	touch $@

# The registry's build image can carry NodeSource's nodejs, which bundles
# npm and conflicts with Ubuntu's npm package: install nodejs first and
# add npm only if it is still missing.
setup-linux:
	which npm > /dev/null 2>&1 || (apt-get update && apt-get -y install nodejs)
	which npm > /dev/null 2>&1 || apt-get -y install npm

test:
	go test -race ./...


lint:
	gofmt -l .
	cd webapp && npm run check
	go vet ./...


clean:
	rm -rf bin module.tar.gz webapp/node_modules webapp/dist/assets webapp/dist/index.html
