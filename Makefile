IMG ?= ghcr.io/marauderrrr/nutanix-lb-operator:latest

.PHONY: all build test vet fmt docker-build docker-push deploy undeploy
all: test build

fmt:
	go fmt ./...

vet:
	go vet ./...

test: fmt vet
	go test ./... -coverprofile cover.out

build:
	CGO_ENABLED=0 go build -o bin/manager ./cmd

docker-build:
	docker build -t $(IMG) .

docker-push:
	docker push $(IMG)

deploy:
	cd config/manager && kustomize edit set image controller=$(IMG)
	kubectl apply -k config/default

undeploy:
	kubectl delete -k config/default
