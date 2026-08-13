REGISTRY ?= ghcr.io/gprojectdev
TAG      ?= dev

.PHONY: all tidy fmt vet build test docker-build docker-push install deploy undeploy

all: build

tidy:
	go mod tidy

fmt:
	go fmt ./...

vet:
	go vet ./...

# The first thing to run after cloning: this repository's Go code has not been
# compiled in the environment it was written in.
build: fmt vet
	go build -o bin/controller ./cmd/controller
	go build -o bin/agent      ./cmd/agent

test:
	go test ./... -count=1

docker-build:
	docker build --build-arg BINARY=controller -t $(REGISTRY)/gpu-cr-controller:$(TAG) .
	docker build --build-arg BINARY=agent      -t $(REGISTRY)/gpu-cr-agent:$(TAG) .

docker-push:
	docker push $(REGISTRY)/gpu-cr-controller:$(TAG)
	docker push $(REGISTRY)/gpu-cr-agent:$(TAG)

install:
	kubectl apply -f config/namespace.yaml
	kubectl apply -f config/crd/
	kubectl apply -f config/rbac/

deploy: install
	kubectl apply -f config/manager/

undeploy:
	-kubectl delete -f config/manager/
	-kubectl delete -f config/rbac/
	-kubectl delete -f config/crd/
