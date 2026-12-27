SHELL := /bin/sh
WEB := ../telemetry-website
BIN := bin/telemetry
.PHONY: build frontend backend test smoke run check release

build: backend

$(WEB)/node_modules/.error-hub-deps: $(WEB)/package-lock.json $(WEB)/package.json
	cd $(WEB) && npm ci --prefer-offline --no-fund --no-audit --registry=https://registry.npmjs.org
	touch $@

frontend: $(WEB)/node_modules/.error-hub-deps
	cd $(WEB) && npm run build -- --outDir "$(CURDIR)/ui/dist" --emptyOutDir

backend: frontend
	mkdir -p bin
	go build -trimpath -tags embed_ui -o $(BIN) ./cmd/error-hub

test:
	go test -race ./... && go vet ./...

smoke: build
	cd $(WEB) && npm test

check: test smoke

release: frontend
	bash deploy/package.sh

run: build
	./$(BIN)
