.DEFAULT_GOAL := help
.PHONY: help build dist cask fmt lint test cover e2e e2e-kind e2e-live demo demo-mcp demo-ask demo-down dev

help: ## Show the targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-z0-9-]+:.*## / {printf "  %-10s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

VERSION ?= $(or $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//'),dev)

build: ## Build bin/corectx
	go build -ldflags "-X github.com/benkelly/corectx/internal/mcpserver.Version=$(VERSION)" -o bin/corectx ./cmd/corectx

dist: ## Build the release archives for macOS and Linux, and dist/checksums.txt
	scripts/dist $(VERSION)

cask: ## Write Casks/corectx.rb for the release VERSION, from its checksums.txt
	@mkdir -p Casks
	scripts/cask $(VERSION) $(CHECKSUMS) > Casks/corectx.rb.tmp || { rm -f Casks/corectx.rb.tmp; exit 1; }
	mv Casks/corectx.rb.tmp Casks/corectx.rb

fmt: ## Format the Go and Terraform files
	gofmt -w .
	terraform fmt -recursive deploy/terraform

lint: ## Check formatting, go vet, shell scripts, the Helm chart, and Terraform
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo "Run make fmt." >&2; exit 1; }
	go vet ./...
	shellcheck scripts/demo scripts/e2e scripts/e2e-kind scripts/dist scripts/dist-test scripts/cask scripts/cask-test scripts/draft-release scripts/draft-release-test scripts/images-test
	scripts/images-test
	scripts/dist-test
	helm lint deploy/helm/corectx --set s3.endpoint=lint.example:9000
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set mcp.existingSecret=mcp-token | grep -A3 'name: CORECTX_MCP_TOKEN' | grep -q 'name: "mcp-token"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 | grep -q CORECTX_MCP_TOKEN
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/live.yaml | grep -cE '^kind: (CustomResourceDefinition|ValidatingAdmissionPolicy|ValidatingAdmissionPolicyBinding|ClusterRole)$$')" = 5
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 | grep -qE 'inspectrequests|ValidatingAdmissionPolicy'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true | grep -qE 'inspectbaselines|InspectBaseline|corectx-baseline'
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/baselines.yaml | grep -cE '^kind: (CustomResourceDefinition|ValidatingAdmissionPolicy|ValidatingAdmissionPolicyBinding|ClusterRole)$$')" = 7
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/baselines.yaml | grep -cE '^  name: (inspectbaselines.corectx.dev|corectx-inspectbaseline|corectx-baseline-(reader|recorder|approver|admin))$$')" = 7
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set baselines.recordings=7 --show-only templates/baselines.yaml | grep -qF 'object.spec.sources.size() >= 7'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/mcp.yaml | grep -q 'serviceAccountName: t-mcp'
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/mcp.yaml | grep -B2 'name: t-mcp-baseline-reader$$' | grep -c '^kind: ClusterRoleBinding$$')" = 1
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set 'live.namespaces={shop,web}' --show-only templates/mcp.yaml | grep -B2 'name: t-mcp-baseline-reader$$' | grep -c '^kind: RoleBinding$$')" = 2
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/mcp.yaml | grep -c '^  name: corectx-baseline-reader$$')" = 1
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/agent.yaml | grep -A2 'apiGroups: \[apps\]' | tr -d '\n' | grep -q 'resources: \[replicasets\] *verbs: \[get\]'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -A2 'apiGroups: \[apps\]' | tr -d '\n' | grep -q 'resources: \[replicasets\] *verbs: \[get\]'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/mcp.yaml | grep -q CORECTX_BASELINES
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_ENABLED | grep -q 'value: "true"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set 'baselines.compare={build,mapped}' --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_COMPARE | grep -qF 'value: "[\"build\",\"mapped\"]"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set 'baselines.show={unknown}' --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_SHOW | grep -qF 'value: "[\"unknown\"]"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set baselines.names=true --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set baselines.names=true --show-only templates/agent.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set baselines.enabled=true --set baselines.names=true --show-only templates/controller.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=false --set baselines.names=true --show-only templates/agent.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set baselines.enabled=false --set baselines.names=true --show-only templates/controller.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/agent.yaml | grep -A1 CORECTX_BASELINES_NAMES | grep -q 'value: "true"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_KEEP_REPLACED | grep -q 'value: "168h"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set baselines.enabled=true --set baselines.tolerance.rss=20% --show-only templates/mcp.yaml | grep -A1 CORECTX_BASELINES_TOLERANCE | grep -qF 'value: "{\"files\":\"50%\",\"rss\":\"20%\",\"threads\":\"50%\"}"'
	for v in baselines.enabled=yes 'baselines.compare={build,shell}' baselines.names=yes baselines.tolerance.rss=100 baselines.tolerance.rss=1000% baselines.tolerance.cpu=50% 'baselines.show={exploit}' baselines.recordings=0 baselines.recordings=21 baselines.keepReplaced=7d; do err=$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set "$$v" 2>&1 || true); printf '%s\n' "$$err" | grep -qF "$${v%%=*}" || { echo "not refused: $$v" >&2; exit 1; }; done
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/agent.yaml | grep -q "hostPID: true"
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -q 'kind: Deployment'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -q "hostPID: true"
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 | grep -q 'name: t-controller'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set 'live.autoApprove={}' --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_AUTO_APPROVE | grep -q 'value: ""'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_ENABLED | grep -q '"true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/mcp.yaml | grep -q CORECTX_LIVE_ENABLED
	! grep -nE 'allowedTools mcp__corectx( |$$)|"mcp__corectx"' scripts/demo docs/quickstart.md
	! grep -nE '^[[:space:]]*UID=' README.md docs/*.md
	! grep -n '@latest' Dockerfile
	! grep -n ':latest' deploy/kind/s3.yaml
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/mcp.yaml | grep -A1 CORECTX_REDACT_PATTERNS | grep -qF 'value: "[]"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set redaction.strict=true --show-only templates/mcp.yaml | grep -A1 CORECTX_REDACT_STRICT | grep -qF 'value: "true"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set-json 'redaction.patterns=["a,b\"c"]' --set-json 'redaction.names=["pin"]' --show-only templates/mcp.yaml | grep -A1 CORECTX_REDACT_PATTERNS | grep -qF 'value: "[\"a,b\\\"c\"]"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_MAX_PAUSE | grep -q '"5s"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_MAX_CORE_SIZE | grep -q '"2Gi"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.maxCoreSize=1Gi --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_MAX_CORE_SIZE | grep -q '"1Gi"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.maxCoreSize=1Gi --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_MAX_CORE_SIZE | grep -q '"1Gi"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_DUMP_RATE | grep -q '"128Mi"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.dumpRate=64Mi --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_DUMP_RATE | grep -q '"64Mi"'
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set 'live.namespaces={shop,web}' --show-only templates/mcp.yaml | grep -c '^kind: RoleBinding$$')" = 2
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set 'live.namespaces={shop}' --show-only templates/mcp.yaml | grep -q '^kind: ClusterRoleBinding$$'
	test "$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set-json mcp.maxResult=1000000 --set-json live.maxOpenRequests=1000000 --set-json live.maxJobsPerNode=1000000 --set-json live.maxJobsPerCluster=1000000 | grep -c 'value: "1000000"')" = 4
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_BUCKET | grep -q 'value: "corectx-live"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_S3_SECRET | grep -q 'value: "lk"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_BUCKET | grep -q 'value: "corectx-live"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/mcp.yaml | grep -A3 CORECTX_LIVE_S3_ACCESS_KEY | grep -q 'name: "lk", key: read-access-key'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/mcp.yaml | grep -A3 CORECTX_LIVE_S3_SECRET_KEY | grep -q 'name: "lk", key: read-secret-key'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_KEEP_CORES | grep -q 'value: "24h"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_KEEP_CORES | grep -q 'value: "24h"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.keepCores=2h --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_KEEP_CORES | grep -q 'value: "2h"'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --set live.allowCore=true --show-only templates/mcp.yaml | grep -A1 CORECTX_LIVE_ALLOW_CORE | grep -q 'value: "true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/mcp.yaml | grep -q CORECTX_LIVE_ALLOW_CORE
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --set live.allowCore=true --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_ALLOW_CORE | grep -q 'value: "true"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -q CORECTX_LIVE_ALLOW_CORE
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.allowCore=true >/dev/null 2>&1
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --set live.keepCores=2h --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_KEEP_CORES | grep -q 'value: "2h"'
	err=$$(helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.keepCores=5m59s 2>&1 || true); printf '%s\n' "$$err" | grep -q live.keepCores
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.keepCores=6m >/dev/null
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -A3 CORECTX_LIVE_S3_DELETE_ACCESS_KEY | grep -q 'name: "lk", key: delete-access-key'
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live --set live.s3.existingSecret=lk --show-only templates/controller.yaml | grep -A3 CORECTX_LIVE_S3_DELETE_SECRET_KEY | grep -q 'name: "lk", key: delete-secret-key'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -q CORECTX_LIVE_S3_DELETE
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.bucket=corectx-live >/dev/null 2>&1
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --set live.s3.existingSecret=lk >/dev/null 2>&1
	helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true --show-only templates/controller.yaml | grep -A1 CORECTX_LIVE_S3_SECRET | grep -q 'value: "corectx-s3"'
	! helm template t deploy/helm/corectx --set s3.endpoint=x:1 --set live.enabled=true | grep -q CORECTX_LIVE_BUCKET
	grep -q mcp__corectx__get_card scripts/demo
	grep -q mcp__corectx__get_card docs/quickstart.md
	terraform fmt -check -recursive deploy/terraform
	terraform -chdir=deploy/terraform init -backend=false -input=false >/dev/null
	terraform -chdir=deploy/terraform validate
	terraform -chdir=deploy/terraform test >/dev/null

test: ## Run go vet, unit tests, the golden crash cards, the golden cask, and the draft release script
	go vet ./...
	go test -race ./...
	scripts/cask-test
	scripts/draft-release-test

cover: ## Write coverage.out and print the total coverage
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

e2e: ## Crash the demo programs in Docker and print their cards
	docker build -t corectx .
	docker run --rm --ulimit core=-1 corectx /src/scripts/e2e

e2e-live: ## Attach gdb and dlv to running processes, in a privileged container
	docker build -t corectx .
	docker run --rm --privileged corectx sh -c 'cd /src && go test -tags live -count=1 -v -run "TestLiveSnapshot|TestLiveProfile|TestLiveMemfdPath" ./internal/live ./internal/capture'

e2e-kind: ## Check the InspectRequest and InspectBaseline schemas, policies, and RBAC in kind. Changes kernel.core_pattern of the Docker host until it exits
	scripts/e2e-kind

demo: ## Create the kind cluster, install the chart, crash two jobs, print the cards
	scripts/demo

demo-mcp: ## Forward the MCP server to localhost:8080
	scripts/demo mcp

demo-ask: ## Ask OpenCode to explain the newest SIGSEGV, or Claude Code with AGENT=claude (uses a model)
	scripts/demo ask

demo-down: ## Delete the cluster and restore the kernel settings
	scripts/demo down

dev: demo demo-mcp ## Run the demo, then keep the MCP server forwarded
