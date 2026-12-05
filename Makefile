BIN        := bin
IMAGE_REPO ?= ghcr.io/mateuszoleksy
IMAGE_TAG  ?= dev
VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# bpf2go needs a clang with the BPF target. Apple's clang lacks it; Homebrew LLVM works.
BPF_CLANG  ?= $(shell [ -x /opt/homebrew/opt/llvm/bin/clang ] && echo /opt/homebrew/opt/llvm/bin/clang || echo clang)
BPF_STRIP  ?= $(shell [ -x /opt/homebrew/opt/llvm/bin/llvm-strip ] && echo /opt/homebrew/opt/llvm/bin/llvm-strip || echo llvm-strip)

.PHONY: all build test proto bpf generate demo run images deploy deploy-release redeploy undeploy traffic traffic-down fmt vet

all: build

$(BIN):
	mkdir -p $(BIN)

## proto: regenerate gRPC/protobuf Go code
proto: | $(BIN)
	go build -o $(BIN)/protoc-gen-go google.golang.org/protobuf/cmd/protoc-gen-go
	go build -o $(BIN)/protoc-gen-go-grpc google.golang.org/grpc/cmd/protoc-gen-go-grpc
	protoc -I proto \
		--plugin=protoc-gen-go=$(BIN)/protoc-gen-go \
		--plugin=protoc-gen-go-grpc=$(BIN)/protoc-gen-go-grpc \
		--go_out=. --go_opt=module=github.com/mateuszoleksy/heron \
		--go-grpc_out=. --go-grpc_opt=module=github.com/mateuszoleksy/heron \
		proto/heron/v1/heron.proto

## bpf: compile the eBPF program and regenerate Go bindings
bpf:
	BPF2GO_CC=$(BPF_CLANG) BPF2GO_STRIP=$(BPF_STRIP) go generate ./internal/agent/...

generate: proto bpf

## build: build all binaries for the host (agent/hub are linux-only at runtime)
build: | $(BIN)
	go build -ldflags "-X main.version=$(VERSION)" -o $(BIN)/heron ./cmd/heron
	GOOS=linux go build -o $(BIN)/heron-agent-linux ./cmd/heron-agent
	GOOS=linux go build -o $(BIN)/heron-hub-linux ./cmd/heron-hub

test:
	go test ./...

vet:
	go vet ./...
	GOOS=linux go vet ./...

fmt:
	gofmt -w cmd internal

## demo: run the TUI on synthetic data (no cluster needed)
demo:
	go run ./cmd/heron --demo

## run: run the TUI against the cluster in the current kubeconfig context
run:
	go run ./cmd/heron

images:
	docker build --target agent -t $(IMAGE_REPO)/heron-agent:$(IMAGE_TAG) .
	docker build --target hub   -t $(IMAGE_REPO)/heron-hub:$(IMAGE_TAG) .

## deploy: install with the locally built :dev images (deploy/dev overlay)
deploy:
	kubectl apply -k deploy/dev

## deploy-release: install published GHCR images, e.g. TAG=latest, TAG=sha-de68c77, TAG=0.1.0
TAG ?= main
deploy-release:
	kubectl kustomize deploy/base \
		| sed -E 's#(ghcr.io/mateuszoleksy/heron-(agent|hub)):main#\1:$(TAG)#' \
		| kubectl apply -f -
	kubectl -n heron rollout status daemonset/heron-agent --timeout=120s
	kubectl -n heron rollout status deployment/heron-hub --timeout=120s

## redeploy: rebuild images and restart the pods so they pick them up
## (the :dev tag doesn't change, so a plain apply would keep the old pods)
redeploy: images deploy
	kubectl -n heron rollout restart daemonset/heron-agent deployment/heron-hub
	kubectl -n heron rollout status daemonset/heron-agent --timeout=120s
	kubectl -n heron rollout status deployment/heron-hub --timeout=120s

undeploy:
	kubectl delete -k deploy/dev --ignore-not-found

## traffic: deploy a demo workload (namespace heron-demo) that generates flows,
## including refused connects and timeouts for the health views
traffic:
	kubectl apply -f deploy/examples/traffic.yaml

traffic-down:
	kubectl delete -f deploy/examples/traffic.yaml --ignore-not-found
