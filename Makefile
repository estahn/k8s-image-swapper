SOURCE_FILES?=./...
TEST_PATTERN?=.
TEST_OPTIONS?=
AWSMOCK_IMAGE?=motoserver/moto:5.2.7@sha256:9d6a02f85c40484818cece7a5f54cb27ca4a5eabcfe395c8da1462dcd4997219
AWSMOCK_PORT?=5000
AWSMOCK_CONTAINER?=k8s-image-swapper-awsmock

.PHONY: help $(MAKECMDGOALS)
.DEFAULT_GOAL := help

# containers_image_openpgp builds go.podman.io/image with its pure Go OpenPGP
# code instead of gpgme, which needs cgo and libgpgme. Every go build, test and
# lint of this module must set it.
GO_TAGS?=containers_image_openpgp

export GO111MODULE := on
export GOPROXY = https://proxy.golang.org,direct

help: ## List targets & descriptions
	@cat Makefile* | grep -E '^[a-zA-Z_-]+:.*?## .*$$' | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "\033[36m%-30s\033[0m %s\n", $$1, $$2}'

setup: ## Install dependencies
	go mod download
	go mod tidy

test: ## Run tests
	LC_ALL=C go test -tags $(GO_TAGS) $(TEST_OPTIONS) -failfast -race -coverpkg=./... -covermode=atomic -coverprofile=coverage.txt $(SOURCE_FILES) -run $(TEST_PATTERN) -timeout=5m

cover: test ## Run tests and open coverage report
	go tool cover -html=coverage.txt

fmt: ## gofmt and goimports all go files
	gofmt -l -w .
	goimports -l -w .

build: ## Build the binary
	CGO_ENABLED=0 go build -tags $(GO_TAGS) -trimpath -o k8s-image-swapper .

lint: ## Run linters
	golangci-lint run --build-tags $(GO_TAGS)

e2e: ## Run end-to-end tests
	go test -v -run TestHelmDeployment ./test

awsmock-up: ## Start a moto server that emulates AWS (ECR, STS) on localhost
	@docker inspect $(AWSMOCK_CONTAINER) >/dev/null 2>&1 || docker run -d --rm --name $(AWSMOCK_CONTAINER) -p 127.0.0.1:$(AWSMOCK_PORT):5000 $(AWSMOCK_IMAGE)
	@for i in $$(seq 1 30); do curl -sf http://127.0.0.1:$(AWSMOCK_PORT)/moto-api/ >/dev/null && exit 0; sleep 1; done; echo "moto did not start"; exit 1

awsmock-down: ## Stop the moto server started by awsmock-up
	-docker stop $(AWSMOCK_CONTAINER)

test-awsmock: ## Run the AWS integration tests against moto (needs awsmock-up; skopeo for the image copy test)
	AWS_ENDPOINT_URL=http://127.0.0.1:$(AWSMOCK_PORT) go test $(TEST_OPTIONS) -tags awsmock,$(GO_TAGS) -race -count=1 -run AWSMock -v ./pkg/registry/...
