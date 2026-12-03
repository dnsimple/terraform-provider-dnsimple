TEST         ?= ./internal/...
WEBSITE_REPO = github.com/hashicorp/terraform-website
PKG_NAME     = dnsimple
HOSTNAME     = registry.terraform.io
NAMESPACE    = dnsimple
BINARY       = terraform-provider-${PKG_NAME}
VERSION      = $(shell git describe --tags --always | cut -c 2-)
OS_ARCH      := $(shell echo "$$(uname -s)_$$(go env GOARCH)" | tr A-Z a-z)

# Pinned and run through `go run`, so every machine and CI format with the same rules
# without gofumpt having to be installed or on PATH.
GOFUMPT_VERSION = v0.12.0
GOFUMPT         = go run mvdan.cc/gofumpt@$(GOFUMPT_VERSION)

.PHONY: default
default: build

.PHONY: build
build: fmtcheck
	go install

.PHONY: install
install: build
	mkdir -p ~/.terraform.d/plugins/${HOSTNAME}/${NAMESPACE}/${PKG_NAME}/${VERSION}/${OS_ARCH}
	mv ${GOPATH}/bin/${BINARY} ~/.terraform.d/plugins/${HOSTNAME}/${NAMESPACE}/${PKG_NAME}/${VERSION}/${OS_ARCH}

.PHONY: test
test: fmtcheck
	go test $(TEST) $(TESTARGS)

.PHONY: testacc
testacc: fmtcheck
	TF_ACC=1 go test $(TEST) $(TESTARGS) -timeout 10m $(ARGS)

.PHONY: sweep
sweep:
	go run $(CURDIR)/tools/sweep/main.go

.PHONY: fmt
fmt:
	$(GOFUMPT) -l -w .

# Fails on a formatting diff, and also when gofumpt itself fails to run, which
# previously printed nothing on stdout and so passed the check. gofumpt -d exits
# non-zero on a diff too, so a diff is checked first.
.PHONY: fmtcheck
fmtcheck:
	@out="$$($(GOFUMPT) -d -e .)"; status=$$?; \
	if [ -n "$$out" ]; then echo "$$out"; echo "Formatting issues found. Run 'make fmt' to fix them."; exit 1; fi; \
	if [ $$status -ne 0 ]; then echo "gofumpt failed to run (see above)."; exit 1; fi

.PHONY: vet
vet:
	go vet ./...

# Formatting, static analysis and unchecked errors, as run in CI.
.PHONY: lint
lint: fmtcheck vet errcheck

.PHONY: errcheck
errcheck:
	@sh -c "'$(CURDIR)/scripts/errcheck.sh'"

.PHONY: website
website:
	@echo "Use this site to preview markdown rendering: https://registry.terraform.io/tools/doc-preview"
