.DEFAULT_GOAL := help

# Pinned tool versions — kept here so `make` is reproducible and nobody has to
# remember to `go install` anything first. They run via `go run`.
CONTROLLER_GEN := go run sigs.k8s.io/controller-tools/cmd/controller-gen@v0.18.0
SETUP_ENVTEST  := go run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.21
ENVTEST_K8S_VERSION := 1.33.0
IMG_TAG ?= 0.1.0
IMG_PREFIX ?= ghcr.io/asif/plinth

.PHONY: help generate manifests fmt vet test test-unit race build run \
        docker-build kind-up kind-down install deploy undeploy render tf-validate

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

## --- Codegen (run after changing api/ or the rbac/webhook markers) ---
generate: ## Regenerate DeepCopy methods
	$(CONTROLLER_GEN) object paths=./api/...

manifests: ## Regenerate the CRD and RBAC role from markers
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=config/crd/bases
	$(CONTROLLER_GEN) rbac:roleName=plinth-manager-role paths=./... output:rbac:artifacts:config=config/rbac
	@echo "note: config/webhook/manifests.yaml is hand-finalized (cert wiring); not regenerated."

## --- Go ---
fmt: ## gofmt the tree
	go fmt ./...

vet: ## go vet
	go vet ./...

test: ## Run all tests, including the envtest controller suite
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		go test -race -covermode=atomic -coverprofile=cover.out ./...

test-unit: ## Run only the tests that don't need envtest (fast)
	go test -race ./internal/activator/... ./internal/webhook/...

race: ## Alias for the full race-detector test run
	$(MAKE) test

build: ## Compile all three binaries
	go build ./...

run: manifests generate ## Run the manager locally against your kubeconfig (no webhooks)
	ENABLE_WEBHOOKS=false go run ./cmd/manager

## --- Images ---
docker-build: ## Build all three images (manager, activator, echo) at IMG_TAG
	docker build -t $(IMG_PREFIX)-manager:$(IMG_TAG)   --build-arg SERVICE=manager   -f docker/Dockerfile .
	docker build -t $(IMG_PREFIX)-activator:$(IMG_TAG) --build-arg SERVICE=activator -f docker/Dockerfile .
	docker build -t $(IMG_PREFIX)-echo:$(IMG_TAG)      --build-arg SERVICE=echo      -f docker/Dockerfile .

## --- Kubernetes ---
render: ## Render the full install (sanity check before applying)
	kubectl kustomize config/default

install: ## Install just the CRD
	kubectl apply -k config/crd

deploy: ## Install the whole platform (needs cert-manager in the cluster)
	kubectl apply -k config/default

undeploy: ## Remove the platform
	kubectl delete -k config/default

kind-up: ## Build, load, and deploy everything to a local kind cluster + the samples
	./scripts/kind-up.sh

kind-down: ## Delete the local kind cluster
	kind delete cluster --name plinth

## --- Terraform ---
tf-validate: ## Validate the dev infra without touching cloud state
	cd terraform/envs/dev && terraform init -backend=false && terraform validate
