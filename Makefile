.DEFAULT_GOAL := help
SHELL := /bin/bash

# Dev targets tee to logs/ so an agent can read what the server actually did.
define setup_env
	$(eval include $(1))
	$(eval export)
endef

.PHONY: help
help: ## List available targets
	@grep -hE '^[a-zA-Z0-9_-]+:.*?## ' $(MAKEFILE_LIST) \
		| awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-14s\033[0m %s\n", $$1, $$2}'

.PHONY: build
build: ## Build the server binary into bin/
	go build -o bin/kalshi-real-time .

.PHONY: test
test: ## Run tests
	go test ./...

.PHONY: lint
lint: ## Vet and check formatting
	go vet ./...
	@test -z "$$(gofmt -l .)" || { echo "unformatted:"; gofmt -l .; exit 1; }

.PHONY: run
run: build ## Run the server, tee to logs/server.log
	@mkdir -p logs
	$(call setup_env, .env)
	./bin/kalshi-real-time 2>&1 | tee logs/server.log

.PHONY: run-dev
run-dev: ## Run with hot reload (air), tee to logs/server.log
	@mkdir -p logs
	$(call setup_env, .env)
	air 2>&1 | tee logs/server.log

.PHONY: smoke
smoke: ## Smoke test connectivity to the Kalshi API
	$(call setup_env, .env)
	./smoke_test.py

# --- Deployment ---------------------------------------------------------
#
# Images are tagged with the git hash for traceability, falling back to a
# timestamp outside a repository. DOCKER_REPO defaults to the Docker Hub account
# the cluster already pulls from.

DOCKER_REPO ?= brojonat

# := not =, and evaluated exactly once. With recursive assignment the fallback
# `date` re-runs at every reference, so the image gets pushed under one
# timestamp and the Deployment asks for another -- an ImagePullBackOff whose
# cause is invisible in the manifest.
RESOLVED_TAG := $(shell git rev-parse --short HEAD 2>/dev/null || date +%Y%m%d-%H%M%S)
IMG_TAG ?= $(RESOLVED_TAG)
IMG := $(DOCKER_REPO)/kalshi-real-time:$(IMG_TAG)

.PHONY: docker-build
docker-build: ## Build the container image
	docker build -t $(IMG) -f Dockerfile .

.PHONY: docker-push
docker-push: docker-build ## Build and push the container image
	docker push $(IMG)

.PHONY: k8s-preview
k8s-preview: ## Render the manifests without applying them
	@kustomize build --load-restrictor=LoadRestrictionsNone k8s/prod | 	sed -e "s;{{DOCKER_REPO}};$(DOCKER_REPO);g" -e "s;{{IMG_TAG}};$(IMG_TAG);g"

.PHONY: deploy
deploy: docker-push ## Build, push, and apply to the cluster
	@test -f .env.prod || { echo ".env.prod is missing; see .env.example"; exit 1; }
	kustomize build --load-restrictor=LoadRestrictionsNone k8s/prod | 	sed -e "s;{{DOCKER_REPO}};$(DOCKER_REPO);g" -e "s;{{IMG_TAG}};$(IMG_TAG);g" | 	kubectl apply -f -
	kubectl rollout status deployment/kalshi-real-time --timeout=120s

.PHONY: k8s-status
k8s-status: ## Show deployment, pods, and ingress
	kubectl get deployment,pod,svc,ingress -l app=kalshi-real-time
	kubectl get ingress kalshi-real-time-ingress

.PHONY: k8s-logs
k8s-logs: ## Tail the deployment logs
	kubectl logs -f deployment/kalshi-real-time

.PHONY: k8s-restart
k8s-restart: ## Restart the deployment (picks up a changed secret)
	kubectl rollout restart deployment/kalshi-real-time

.PHONY: k8s-delete
k8s-delete: ## Remove everything this project deployed
	kustomize build --load-restrictor=LoadRestrictionsNone k8s/prod | 	sed -e "s;{{DOCKER_REPO}};$(DOCKER_REPO);g" -e "s;{{IMG_TAG}};$(IMG_TAG);g" | 	kubectl delete -f -

.PHONY: clean
clean: ## Remove build artifacts and logs
	rm -rf bin logs tmp
