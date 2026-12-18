GO ?= go
BIN := bin/hilo

.PHONY: build test race e2e integration compat compat-live lint fmt schema snapshot clean

build:
	$(GO) build -trimpath -o $(BIN) ./cmd/hilo

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

e2e:
	$(GO) test -count=1 ./test/e2e

# Creates a kind cluster with its own kubeconfig, runs the suite and deletes
# the cluster. Set HILO_IT_HELM3 and HILO_IT_HELM4 to Helm binaries to also
# check interoperability with the Helm CLI.
integration:
	HILO_IT_KIND=1 $(GO) test -tags integration -count=1 -timeout 30m ./test/integration

compat:
	$(GO) test -count=1 ./test/compat

# Needs Ruby with the hiera and hiera-eyaml gems.
compat-live:
	HILO_COMPAT_LIVE=2000 $(GO) test -count=1 -timeout 60m -run TestHieraLive ./test/compat

lint:
	golangci-lint run ./...

fmt:
	golangci-lint fmt ./...

schema:
	HILO_UPDATE_SCHEMA=1 $(GO) test -count=1 -run TestSchemaUpToDate ./internal/config

snapshot:
	goreleaser release --snapshot --clean --skip=sign,sbom,docker

clean:
	rm -rf bin dist
