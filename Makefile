# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

# --- make behaviour ----------------------------------------------------------
# Prefer bash for its `pipefail`, which stops a failing producer in `gocover-cobertura < coverage.out | sed ...` from being masked by a succeeding sed. CAVEAT: .SHELLFLAGS arrived in make 3.82, so on Apple's bundled make 3.81 this line is silently ignored and pipefail is OFF — never rely on it for correctness in a recipe (the deploy sweep records exit statuses explicitly for exactly this reason). Detected rather than hardcoded: the dashboard_check CI job runs make on node:22-alpine, which ships busybox sh and no bash. Every recipe below is POSIX sh, so plain sh loses only pipefail. Deliberately no -e/-u either: recipes rely on `|| true`, and every loop carries its own `set -e`.
BASH := $(shell command -v bash 2>/dev/null)
ifneq ($(BASH),)
SHELL := $(BASH)
.SHELLFLAGS := -o pipefail -c
endif
# An interrupted `go build -o $@` must not leave a truncated binary that later looks up-to-date.
.DELETE_ON_ERROR:
.DEFAULT_GOAL := help

# Discover every Lambda entrypoint anywhere in the tree. go.work stitches
# submodule Go modules (cloud-components, src/mcp_stack, ...) into one
# workspace, so `go build` from rmng's root resolves them all uniformly.
# Generated and vendored trees are pruned so a stray *_main.go under cdk.out/ or node_modules/ can never mint a phantom lambda target.
MAIN_FILES := $(shell find . \( -name .git -o -name node_modules -o -name build -o -name 'cdk.out*' \) -prune -o -type f -path '*/*_main.go' -print)
BINARY_NAME := bootstrap

# Shared by the in-tree lambda rule and the optional-module loop, so the two can never drift.
GO_LAMBDA_ENV := GOOS=linux GOARCH=arm64 CGO_ENABLED=0
GO_LAMBDA_FLAGS := -ldflags "-s -w" -tags "lambda.norpc" -trimpath

# Assign env variables if they are not empty. If empty, use default.
REGION := $(or $(AWS_REGION), $(shell aws configure get region))
PROFILE := $(or $(AWS_PROFILE), default)

# Publish Version - required when running make publish (e.g. make publish PUBLISH_VERSION=1.0.0)
PUBLISH_VERSION ?= $(shell head -n1 VERSION)
PUBLISH_REGION ?= us-east-1

# Deployment group ordering derived from cdk/Stackfile.yaml. Cached on first use so targets that need no group list (test, lint, clean, ...) never shell out. stderr is intentionally not silenced: a parse error used to collapse this to an empty list, turning `make deploy-all` into a no-op that still exited 0.
CDK_STACK_GROUPS = $(eval CDK_STACK_GROUPS := $(shell python3 scripts/cfn_stack_parser.py --stackfile cdk/Stackfile.yaml --format groups))$(CDK_STACK_GROUPS)

# The same Stackfile graph bucketed into waves: every group in a wave is independent of the
# others in it, and a wave only starts once the previous one has fully landed. The parser
# prints one wave per line; packing each wave's groups into one comma-joined word is what
# lets a make word-list carry a list of lists. Same lazy-eval caching as CDK_STACK_GROUPS.
CDK_STACK_WAVES = $(eval CDK_STACK_WAVES := $(shell python3 scripts/cfn_stack_parser.py --stackfile cdk/Stackfile.yaml --format waves | tr ' ' ',' | tr '\n' ' '))$(CDK_STACK_WAVES)

# Groups within a wave deploy concurrently. DEPLOY_JOBS caps how many at once; DEPLOY_JOBS=1
# is the escape hatch that reproduces the old strictly-serial sweep for debugging a bad deploy.
DEPLOY_JOBS ?= $(shell sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || echo 4)

# Lambda binaries are independent links; building them one at a time left 11 of 12 cores idle.
# Capped by RAM as well as cores. Every job is a `go build` that forks its own compile/link
# children, so a runner with many cores and little memory is precisely where the OOM killer
# lands -- and CI runners are routinely 16+ cores on 8 GB. ~1 GB per job is the headroom a Go
# link of an AWS-SDK-heavy binary wants. Memory is normalised to bytes from either source
# first, because a `sysctl || awk /proc/meminfo` pipeline succeeds with empty output on the
# platform that lacks the first command, which would silently mean "no cap at all".
BUILD_CPUS := $(shell sysctl -n hw.ncpu 2>/dev/null || nproc 2>/dev/null || echo 4)
BUILD_MEM_BYTES := $(shell { sysctl -n hw.memsize 2>/dev/null || awk '/^MemTotal:/{print $$2*1024}' /proc/meminfo 2>/dev/null; } | head -n1)
BUILD_JOBS ?= $(shell awk -v c="$(BUILD_CPUS)" -v b="$(BUILD_MEM_BYTES)" 'BEGIN{c=(c+0<1?4:c+0); m=int(b/1073741824); if(m<1)m=c; j=(c<m?c:m); print (j<1?1:j)}')

# Submodules whose unit tests must run as part of `make test`.
# Each submodule listed must expose a `test` target in its own Makefile.
# Why this list exists: ginkgo's package discovery (./src/..., etc.) stops at Go module boundaries, so submodules with their own go.mod are invisible to rmng's `ginkgo` invocation even when their imports resolve via go.work. Builds don't need this list — `go build` crosses module boundaries via go.work just fine.
TEST_SUBMODULES := src/esp-cloud-common src/mcp/mcpserver

# --- Optional add-on modules (auto-detected) ---------------------------------
# Separately-distributed optional modules live in a sibling folder next to this repo (../addon_modules by default; overridable). They are absent from
# open-source checkouts. When the folder is present, the same rmng Makefile also
# builds/tests them — so there is only ONE Makefile to maintain.
OPTIONAL_MODULES_DIR ?= ../addon_modules
SUPERPROJECT_GOWORK ?= $(abspath $(CURDIR)/../go.work)
OPTIONAL_MODULES := $(wildcard $(OPTIONAL_MODULES_DIR)/go.mod)
OPTIONAL_MAIN_FILES := $(if $(OPTIONAL_MODULES),$(shell find $(OPTIONAL_MODULES_DIR) -type f -path '*/*_main.go'))
OPTIONAL_ITEST_DIRS := $(if $(OPTIONAL_MODULES),$(wildcard $(OPTIONAL_MODULES_DIR)/*/itest))

# --- Admin dashboard ---------------------------------------------------------
DASHBOARD_DIR := dashboard
DASHBOARD_DIST := $(DASHBOARD_DIR)/dist
DASHBOARD_STAMP := build/.dashboard-build.stamp
# npm ci writes this file, so it doubles as the install stamp.
DASHBOARD_NPM_STAMP := $(DASHBOARD_DIR)/node_modules/.package-lock.json
DASHBOARD_SRCS := $(shell find $(DASHBOARD_DIR) \( -name node_modules -o -name dist \) -prune -o -type f -print)

# The sign-in page, embedded into the authorize Lambda with go:embed, so everything that compiles Go depends on its stamp.
HOSTED_UI_DIR := src/espuser/hosted-ui
HOSTED_UI_STAMP := build/.hosted-ui-build.stamp
HOSTED_UI_NPM_STAMP := $(HOSTED_UI_DIR)/node_modules/.package-lock.json
HOSTED_UI_SRCS := $(shell find $(HOSTED_UI_DIR) \( -name node_modules -o -name dist \) -prune -o -type f -print)

# --- rmng-lint ---------------------------------------------------------------
RMNG_LINT := build/rmng-lint
LINT_SRCS := $(shell find src/tools/rmng-lint -name '*.go')

all: go_build  ## Build every Lambda binary

help:  ## List the targets that carry a description
	@awk 'BEGIN{FS=":.*##"} /^[a-zA-Z][a-zA-Z0-9_-]*:.*##/{printf "  \033[36m%-24s\033[0m %s\n",$$1,$$2}' $(MAKEFILE_LIST)

## Convert main file to target
## For example, node_main.go -> build/node/$(BINARY_NAME)
define main_to_target
$(patsubst %_main.go,build/%/$(BINARY_NAME),$(notdir $(1)))
endef


# Define TARGETs based on MAIN_FILES
BUILD_TARGETS:=$(foreach main_go,$(MAIN_FILES),$(call main_to_target,$(main_go)))

# Every lambda package, for the shared-dependency warm-up below. Trailing slash and leading
# ./ both come straight from MAIN_FILES, so these are already valid relative package paths.
LAMBDA_PKGS := $(sort $(dir $(MAIN_FILES)))

# Warm the build cache in ONE pass before the parallel one.
#
# All ~47 lambdas share a single dependency graph (aws-sdk-go-v2, jwx, validator, ...). Go's
# build cache dedupes that across *sequential* `go build` calls but not concurrent ones, so
# the -j pass below had every job compiling the same packages simultaneously: measured cold on
# a 12-core box, 107 concurrent toolchain processes peaking at 10.8 GB RSS and 185s wall. That
# is what killed CI -- `signal: killed` (the OOM killer) on aws-sdk-go-v2/service/cognito-
# identityprovider, then the job ran into its 1h timeout. This pass compiles that shared graph
# exactly once, so the parallel pass afterwards is all cache hits: same work drops to 19s at a
# 2.3 GB peak, with all 47 binaries byte-identical to a serial build.
#
# No -o flag: given several main packages `go build` discards the executables and only fills
# the cache, which is the whole point. Costs ~1.6s when the cache is already warm.
#
# -p is passed for the same reason BUILD_JOBS is capped: go defaults it to GOMAXPROCS, i.e.
# every core, which on a high-core/low-RAM runner would reintroduce the OOM inside this pass.
#
# Recursive rather than a plain prerequisite list so -j applies to the ~47 lambda links (and
# their go_deps.sh dependency scans) however make itself was invoked — deploy/setup/synth all
# depend on go_build, and none of their callers (CI, Jenkins, the /deploy skill) pass -j.
go_build: $(HOSTED_UI_STAMP)  ## Build all Lambda binaries into build/<fn>/bootstrap
	@$(GO_LAMBDA_ENV) go build -p $(BUILD_JOBS) $(GO_LAMBDA_FLAGS) $(LAMBDA_PKGS)
	@$(MAKE) --no-print-directory -j$(BUILD_JOBS) $(BUILD_TARGETS) optional-build

# Build optional-module Lambdas (no-op when the folder is absent). Uses the
# superproject workspace so optional-module packages resolve their core imports.
optional-build:
ifneq ($(OPTIONAL_MODULES),)
	@echo "--- building optional-module lambdas ---"
	@GOWORK=$(SUPERPROJECT_GOWORK) $(GO_LAMBDA_ENV) go build -p $(BUILD_JOBS) $(GO_LAMBDA_FLAGS) $(addprefix ./,$(sort $(dir $(OPTIONAL_MAIN_FILES))))
	@printf '%s\n' $(OPTIONAL_MAIN_FILES) | xargs -P $(BUILD_JOBS) -n 1 sh -c '\
		set -e; \
		m="$$1"; \
		out="build/$$(basename $$(dirname "$$m"))/$(BINARY_NAME)"; \
		mkdir -p "$$(dirname "$$out")"; \
		echo "GOWORK=$(SUPERPROJECT_GOWORK) go build -> $$out"; \
		GOWORK=$(SUPERPROJECT_GOWORK) $(GO_LAMBDA_ENV) go build $(GO_LAMBDA_FLAGS) -o "$$out" "./$$(dirname "$$m")"' _
endif

## Create the rule:
##  build/foo/$(BINARY_NAME): foo_main.go build/foo/$(BINARY_NAME).deps
$(foreach main_go,$(MAIN_FILES),$(eval $(call main_to_target,$(main_go)): $(main_go) $(call main_to_target,$(main_go)).deps))

## Rule to create the dependencies file for each main file
##  build/%/$(BINARY_NAME).deps: %_main.go
##      go_deps.sh ...
# go_deps.sh is a prerequisite as well as the recipe, so changing how dependencies
# are computed invalidates the .deps files it previously wrote.
define get_deps
$(call main_to_target,$(1)).deps: $(1) scripts/go_deps.sh
	@./scripts/go_deps.sh $(1) $(call main_to_target,$(1))
endef

# Generate the dependencies files for each main file
$(foreach main_go,$(MAIN_FILES),$(eval $(call get_deps,$(main_go))))
# Include the dependencies files in the build rules (use -include to ignore missing files)
$(foreach main_go,$(MAIN_FILES),$(eval -include $(call main_to_target,$(main_go)).deps))

# Not from the generated .deps: the bundle's content-hashed names stop existing at the next UI build, while the stamp's name is stable.
build/authorize/$(BINARY_NAME): $(HOSTED_UI_STAMP)

$(BUILD_TARGETS):
	mkdir -p $(dir $@)
	$(GO_LAMBDA_ENV) go build $(GO_LAMBDA_FLAGS) -o $@ ./$(dir $<)

# Real file targets, not phony: `npm ci` reruns only when the lockfile moves and `npm run build` only when a dashboard source changes. Both used to rerun on every deploy/setup/synth/publish.
# All dependencies come from public npm, so no registry configuration or credentials are needed.
$(DASHBOARD_NPM_STAMP): $(DASHBOARD_DIR)/package-lock.json $(DASHBOARD_DIR)/package.json
	cd $(DASHBOARD_DIR) && npm ci
	@touch $@

$(DASHBOARD_STAMP): $(DASHBOARD_NPM_STAMP) $(DASHBOARD_SRCS)
	cd $(DASHBOARD_DIR) && npm run build
	@mkdir -p $(dir $@) && touch $@

$(HOSTED_UI_NPM_STAMP): $(HOSTED_UI_DIR)/package-lock.json $(HOSTED_UI_DIR)/package.json
	cd $(HOSTED_UI_DIR) && npm ci
	@touch $@

$(HOSTED_UI_STAMP): $(HOSTED_UI_NPM_STAMP) $(HOSTED_UI_SRCS)
	cd $(HOSTED_UI_DIR) && npm run build
	@mkdir -p $(dir $@) && touch $@

hosted-ui-build: $(HOSTED_UI_STAMP)  ## Build the sign-in page bundle
hosted-ui-test: $(HOSTED_UI_NPM_STAMP)  ## Unit-test the sign-in page
	cd $(HOSTED_UI_DIR) && npm test

# .gitlab-ci.yml (dashboard_check) invokes this name directly.
admin-dashboard-build: $(DASHBOARD_STAMP)  ## Build admin dashboard static assets

# These source files are inputs, never something make should try to build. Empty recipes say so, and that matters here: when matching a slash-free pattern make strips the target's directory first, so a real file such as dashboard/src/utils/matter-gen/setup-payload.ts matches the `setup-%` verb rule below. Its phony go_build prerequisite would then make that file look perpetually out of date, firing one bogus scripts/deploy.sh sweep per shadowed file.
# patsubst normalises the leading ./ that `find .` emits but `find src/tools/rmng-lint` does not, so the one file in both lists is not declared twice.
$(sort $(patsubst ./%,%,$(MAIN_FILES) $(DASHBOARD_SRCS) $(LINT_SRCS))): ;

# --- Group-scoped verbs ------------------------------------------------------
# deploy / setup / diff / destroy / synth / publish all have the same shape: resolve the pattern
# stem to a list of Stackfile groups, then run scripts/deploy.sh once per group with the matching
# flag. `all` means every group; any other stem means just that group.
#
# $(call groups_for,<stem>[,<groups to skip when the stem is `all`>])
groups_for = $(if $(filter all,$1),$(or $(strip $(filter-out $2,$(CDK_STACK_GROUPS))),$(error Stackfile yielded no deployment groups — see the cfn_stack_parser error above)),$1)

# The same, in wave form: a list of comma-joined words, one per wave. A stem naming a single
# group is trivially one wave of one group.
# $(call waves_for,<stem>[,<groups to skip when the stem is `all`>])
COMMA := ,
EMPTY :=
SPACE := $(EMPTY) $(EMPTY)
unpack_wave = $(subst $(COMMA),$(SPACE),$1)
pack_wave = $(subst $(SPACE),$(COMMA),$(strip $1))
# Dropping a skipped group can empty a wave outright; foreach then contributes nothing for it,
# so the wave disappears rather than becoming an empty iteration.
waves_for = $(if $(filter all,$1),$(or $(strip $(foreach w,$(CDK_STACK_WAVES),$(call pack_wave,$(filter-out $2,$(call unpack_wave,$(w)))))),$(error Stackfile yielded no deployment groups — see the cfn_stack_parser error above)),$1)

# make has no builtin reverse; destroy tears groups down in reverse dependency order.
reverse = $(strip $(call reverse_,$1))
reverse_ = $(if $1,$(call reverse_,$(wordlist 2,$(words $1),$1)) $(firstword $1))

# Deploying `claim` stands up a billable KMS CA key, so the all-groups deploy sweep skips it.
# `make deploy-claim` still deploys it on request, and `make publish` still ships its template.
# `sidewalk` is skipped for the same reason in a different currency: it deploys into us-east-1 as well as the backend's own region, and its first deploy creates a Sidewalk device profile. `make deploy-sidewalk` deploys it on request.
DEPLOY_SKIP_GROUPS := claim sidewalk

# Only cdk/apps/rmng.py synthesises AdminDashboardStack (s3deploy.Source.asset -> $(DASHBOARD_DIST)),
# so only rmng-group verbs depend on the dashboard. Every other group deploys without waiting on npm,
# and under `make -j` the dashboard build overlaps go_build instead of blocking it.
needs_dashboard = $(if $(filter rmng all,$1),$(DASHBOARD_STAMP))

# The single sweep body, parameterised through target-specific variables rather than $(call) so
# `$$g` needs no extra escaping. SWEEP_POST runs after each wave.
#
# SWEEP_WAVES is a list of comma-joined group words. Groups inside one word run concurrently;
# one word per group (what destroy-% sets) degrades to exactly the old serial sweep, so there is
# only one sweep implementation to keep correct.
#
# A wave of a single group streams live to the terminal (tee'd to its log) — there is nothing to
# interleave with, and the long rmng deploy is the one you most want to watch. Concurrent groups
# each get their own log and a status line, and a failed group's log is dumped in full so the
# cause does not have to be hunted for under build/cdk/logs.
#
# The .rc file is not paranoia: `deploy.sh | tee` reports tee's status, and pipefail — which
# would fix that — is NOT actually in effect under Apple's make 3.81, which silently ignores
# .SHELLFLAGS (see the note at the top of this file). Writing the real status to a file is what
# keeps a failed deploy from being reported as a success on a developer's Mac. The && / ||
# around it matters too: with a plain `;`, set -e tears down the pipeline's subshell before the
# status can be written, so nothing would be recorded at all.
SWEEP_FLAGS =
SWEEP_REGION = $(REGION)
SWEEP_POST = :
SWEEP_LOGS = build/cdk/logs
# Set by verbs whose *output* is the deliverable rather than a side effect: a concurrent group's
# log is replayed once it finishes, so `make diff` still shows you every group's diff instead of
# a wall of "ok". Left empty for deploy/synth, where the log only matters when something breaks.
SWEEP_SHOW_LOG =
define sweep
@set -e; mkdir -p $(SWEEP_LOGS); \
for wave in $(SWEEP_WAVES); do \
	groups=$$(echo "$$wave" | tr ',' ' '); \
	set -- $$groups; \
	if [ "$(DEPLOY_JOBS)" = "1" ] || [ $$# -eq 1 ]; then \
		for g in $$groups; do \
			{ ./scripts/deploy.sh $(SWEEP_FLAGS) --region $(SWEEP_REGION) --profile $(PROFILE) --stack-group $$g && echo 0 > $(SWEEP_LOGS)/.$$g.rc || echo $$? > $(SWEEP_LOGS)/.$$g.rc; } 2>&1 | tee $(SWEEP_LOGS)/$$g.log; \
			[ "$$(cat $(SWEEP_LOGS)/.$$g.rc)" = 0 ] || exit 1; \
		done; \
	else \
		echo "=== wave: $$groups (up to $(DEPLOY_JOBS) at a time) ==="; \
		rc=0; batch=""; n=0; \
		for g in $$groups; do \
			./scripts/deploy.sh $(SWEEP_FLAGS) --region $(SWEEP_REGION) --profile $(PROFILE) --stack-group $$g > $(SWEEP_LOGS)/$$g.log 2>&1 & \
			batch="$$batch $$!:$$g"; n=$$((n + 1)); \
			if [ $$n -ge $(DEPLOY_JOBS) ]; then \
				$(call await_batch); batch=""; n=0; \
			fi; \
		done; \
		$(call await_batch); \
		[ $$rc -eq 0 ] || exit 1; \
	fi; \
	$(SWEEP_POST); \
done
endef

# Reap one batch of backgrounded group deploys, reporting every outcome rather than stopping at
# the first failure. Expands inside the sweep's shell, so it reads $$batch and updates $$rc.
define await_batch
for pg in $$batch; do \
	p=$${pg%%:*}; g=$${pg##*:}; \
	if wait $$p; then \
		echo "  ok   $$g"; \
		[ -z "$(SWEEP_SHOW_LOG)" ] || cat $(SWEEP_LOGS)/$$g.log; \
	else \
		rc=1; echo "  FAIL $$g — $(SWEEP_LOGS)/$$g.log follows:"; cat $(SWEEP_LOGS)/$$g.log; \
	fi; \
done
endef

deploy: deploy-all      ## Deploy every stack group (skips claim and sidewalk)
setup: setup-all        ## cdk bootstrap every stack group
diff: diff-all          ## cdk diff every stack group
destroy: destroy-all    ## Destroy every stack group, reverse dependency order (asks to confirm; CONFIRM=1 skips)
synth: synth-all        ## cdk synth every stack group
publish: publish-all    ## Synth and publish templates/assets for every stack group

# Rebuild rmng-outputs.json without deploying. deploy-% runs the same command after each
# wave; this target runs it alone, for a checkout that didn't do the deploy itself (e.g. a CI
# job that only runs the itests against an existing stack).
# AWS_PROFILE is deliberately not forced: a runner often has no profile, only boto3's
# default credential chain, and an exported AWS_PROFILE still reaches the script.
GENERATE_OUTPUTS = $(if $(REGION),AWS_REGION=$(REGION)) python3 ./scripts/generate_stack_outputs.py
outputs:  ## Rebuild rmng-outputs.json from the stacks already deployed, deploying nothing
	$(GENERATE_OUTPUTS)

# Prerequisites are second-expanded so needs_dashboard can see the pattern stem. Placed after the
# generated lambda rules above, which must keep single-expansion semantics.
.SECONDEXPANSION:

deploy-%: SWEEP_WAVES = $(call waves_for,$*,$(DEPLOY_SKIP_GROUPS))
# Once per wave, not once per group: alexa/smartthings read rmng-outputs.json at *synth*
# time, so the file has to be refreshed after the rmng wave and before the wave that needs
# it. Per-group it re-queried all 17 stacks 8 times for the same answer.
deploy-%: SWEEP_POST = $(GENERATE_OUTPUTS)
# The gather loop deliberately uses no skip list: prompts for every group are collected up front, claim included, so a long sweep never pauses to ask.
deploy-%: go_build $$(call needs_dashboard,$$*)
	@set -e; for g in $(call groups_for,$*); do \
		python3 scripts/gather_stack_inputs.py --stack-group $$g; \
	done
	$(sweep)
	./scripts/deploy.sh --fetch-and-upload --region $(REGION) --profile $(PROFILE)

setup-%: SWEEP_WAVES = $(call waves_for,$*)
setup-%: SWEEP_FLAGS = --setup
setup-%: go_build $$(call needs_dashboard,$$*)
	$(sweep)

diff-%: SWEEP_WAVES = $(call waves_for,$*)
diff-%: SWEEP_FLAGS = --diff
diff-%: SWEEP_SHOW_LOG = 1
diff-%: go_build $$(call needs_dashboard,$$*)
	$(sweep)

synth-%: SWEEP_WAVES = $(call waves_for,$*)
synth-%: SWEEP_FLAGS = --synth
synth-%: go_build $$(call needs_dashboard,$$*)
	$(sweep)

publish-%: SWEEP_WAVES = $(call waves_for,$*)
publish-%: SWEEP_FLAGS = --publish --version $(PUBLISH_VERSION)
publish-%: SWEEP_REGION = $(PUBLISH_REGION)
publish-%: go_build $$(call needs_dashboard,$$*)
	@test -n "$(PUBLISH_VERSION)" || { echo "Error: PUBLISH_VERSION is empty (missing VERSION file?). Example: make publish PUBLISH_VERSION=1.0.0" >&2; exit 1; }
	$(sweep)
	AWS_REGION=$(PUBLISH_REGION) python3 scripts/upload_stackfile_to_s3.py --version $(PUBLISH_VERSION)

destroy-%: SWEEP_WAVES = $(call reverse,$(call groups_for,$*))
destroy-%: SWEEP_FLAGS = --destroy
# deploy.sh passes --force to cdk, so this is the only confirmation. CONFIRM=1 skips it for CI.
destroy-%:
	@account=$$(aws sts get-caller-identity --profile $(PROFILE) --query Account --output text) || exit 1; \
	echo "About to destroy stack group(s) $(SWEEP_WAVES) in account $$account, $(REGION)."; \
	if [ "$(CONFIRM)" != 1 ]; then \
		printf 'Type the region name to confirm: '; read answer || true; \
		[ "$$answer" = "$(REGION)" ] || { echo "Aborted: nothing destroyed." >&2; exit 1; }; \
	fi
	$(sweep)

# --- Lint / vulnerability scanning / tests ------------------------------------
$(RMNG_LINT): $(LINT_SRCS)
	@mkdir -p build
	go build -o $(RMNG_LINT) ./src/tools/rmng-lint/

lint: $(RMNG_LINT)  ## Run the rmng-lint static analysers over ./src/... and ./test/...
	$(RMNG_LINT) ./src/... ./test/...

# The gated checks live in .golangci.yml. A ./... pattern stops at a nested go.mod, so src/mcp/mcpserver is linted from its own directory; esp-cloud-common is another repo's code and is not gated here.
GOLANGCI_LINT_VERSION ?= v2.14.0

go-lint:  ## Fail on the golangci-lint checks gated in .golangci.yml
	@command -v golangci-lint >/dev/null 2>&1 || go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	@rc=0; export PATH="$(GOPATH_BIN):$$PATH"; \
	golangci-lint run ./src/... ./test/... || rc=1; \
	( cd src/mcp/mcpserver && golangci-lint run --config $(CURDIR)/.golangci.yml ./... ) || rc=1; \
	exit $$rc

go-fmt:  ## Rewrite Go files with the formatters gated in .golangci.yml
	@command -v golangci-lint >/dev/null 2>&1 || go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	PATH="$(GOPATH_BIN):$$PATH" golangci-lint fmt ./src/... ./test/...

# The gated rules live in ruff.toml. Ruff skips what .gitignore skips, so the vendored venv is not scanned.
py-lint:  ## Fail on the Ruff rules gated in ruff.toml
	ruff check .

# govulncheck analyses one module at a time and does not cross go.work boundaries
# (same constraint as TEST_SUBMODULES above), so each module is scanned in its own
# directory. Every module is scanned even if an earlier one reports findings, so the
# full picture surfaces in one run; the target exits non-zero if any module is affected
# or the scan errors — this is a blocking gate.
GOVULNCHECK_VERSION ?= latest
GOPATH_BIN = $(eval GOPATH_BIN := $(shell go env GOPATH)/bin)$(GOPATH_BIN)
VULNCHECK_MODULES := . src/mcp/mcpserver src/esp-cloud-common

vulncheck:  ## Scan every go.work module with govulncheck (blocking gate)
	@command -v govulncheck >/dev/null 2>&1 || go install golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION)
	@rc=0; export PATH="$(GOPATH_BIN):$$PATH"; \
	for m in $(VULNCHECK_MODULES); do \
		echo "=== govulncheck: $$m ==="; \
		( cd "$$m" && govulncheck ./... ) || rc=1; \
	done; \
	if [ "$$rc" -ne 0 ]; then echo "govulncheck: vulnerabilities found or scan error"; exit 1; fi; \
	echo "govulncheck: all modules clean"

TEST_ARGS ?=
# Scope ginkgo to rmng's own module. Submodules with their own go.mod (src/esp-cloud-common, src/mcp/mcpserver) are unreachable here — see TEST_SUBMODULES at the top.
TEST_PACKAGES := ./src/... ./test/infra/...

test: $(HOSTED_UI_STAMP) hosted-ui-test $(TEST_SUBMODULES:%=%-test) py-test  ## Run the sign-in page's and the Python unit tests, then the Go unit tests (ginkgo, with coverage)
	@mkdir -p build/tests
	@rm -f build/tests/*.txt
	@go clean -testcache && TEST_OUTPUT_DIR=$(CURDIR)/build/tests ginkgo --tags "$(GO_BUILD_TAGS)" $(TEST_ARGS) --cover --output-dir=$(CURDIR)/build/coverage --coverprofile=coverage.out $(TEST_PACKAGES)
	@gocover-cobertura < build/coverage/coverage.out | sed "s|<source>$$(pwd)\(.*\)</source>|<source>.\1</source>|g" > build/coverage/coverage.xml
	@cat build/tests/*.txt
ifneq ($(OPTIONAL_MODULES),)
	@echo "--- optional-module tests ---"
	@GOWORK=$(SUPERPROJECT_GOWORK) TEST_OUTPUT_DIR=$(CURDIR)/build/tests ginkgo --tags "$(GO_BUILD_TAGS)" $(TEST_ARGS) $(OPTIONAL_MODULES_DIR)/...
endif

py-test:  ## Run the Python unit tests (no AWS or deployed stack needed)
	pytest test/unittest -q

# Generate one <name>-test target per TEST_SUBMODULES entry, each forwarding to that submodule's own `make test`.
$(TEST_SUBMODULES:%=%-test): %-test: ; $(MAKE) -C $* test

# The MCP tool catalog (docs/mcp/rainmaker-mcp.json) is what the eval framework and the docs
# read as "what tools does this server expose". A snapshot test fails whenever the registry
# and the file disagree; this target is how you settle that, and the diff it produces is the
# review artifact for any change to a tool description.
update-mcp-schema:  ## Regenerate docs/mcp/rainmaker-mcp.json from the MCP tool registry
	@UPDATE_MCP_SCHEMA=1 go test ./src/mcp/handlers/mcp_server/ -run TestToolCatalogMatchesSnapshot -count=1

# Markers live apart from ITEST_ARGS so overriding the args keeps them: the cognito suite disables the shared login provider mid-run. A later -m in ITEST_ARGS still wins.
ITEST_MARKERS ?= not unsafe and not cognito and not sidewalk_mint
ITEST_ARGS ?= -n 12
itest:  ## Run the pytest integration suite against a deployed stack
	pytest test/itest/ $(OPTIONAL_ITEST_DIRS) -v -s --capture=tee-sys --html=build/tests/report.html --self-contained-html --dist=loadgroup -m "$(ITEST_MARKERS)" $(ITEST_ARGS)

# --- Test setup / teardown ---------------------------------------------------
# itest-setup deploys the standalone test webhook mock (cdk/apps/test_infra.py), captures its
# API Gateway URL, and seeds the test users/devices via esp-morpheus. Assumes the
# rmng stack group is already deployed; the notification itest points
# rmng-notifications at this mock.
itest-setup: go_build  ## Deploy the itest webhook mock and seed test data
	cdk bootstrap --qualifier rmng-test --app "python3 cdk/apps/test_infra.py" \
		--toolkit-stack-name CDKToolkit-rmng-test \
		aws://$(shell aws sts get-caller-identity --query Account --output text)/$(REGION)
	cdk deploy --all --app "python3 cdk/apps/test_infra.py" --require-approval never \
		--asset-parallelism true --outputs-file build/cdk/cdk-outputs-test.json
	@echo "Test infra deployed. API Gateway URL:"
	@python3 -c "import json; print(json.load(open('build/cdk/cdk-outputs-test.json'))['rmng-test-infra-base']['ApiGatewayUrl'])"
	./scripts/esp-morpheus admin test-data setup

test-infra-destroy:  ## Destroy the itest webhook mock
	cdk destroy --all --app "python3 cdk/apps/test_infra.py" --force

diagrams:  ## Render docs/diagrams/*.mmd to SVG for ARCHITECTURE.md (needs Node.js)
	python3 scripts/render_architecture_diagrams.py

# cdk/cdk.out is cdk.json's "output". Deploys now write per-group assemblies under
# build/cdk/cdk.out.<group>, but a bare `cdk` invocation still lands there, and nothing
# used to reap it — it had grown to 3.5 GB.
clean:  ## Remove build artifacts (leaves cdk-outputs*.json deploy state alone)
	rm -rf build/ cdk.out/ cdk.out.*/ cdk/cdk.out/ $(DASHBOARD_DIST)

	$(foreach s,$(TEST_SUBMODULES),rm -rf $(s)/build/;)

githooks:  ## Point git at .githooks so the pre-commit secret scan runs
	@git config core.hooksPath .githooks
	@command -v gitleaks >/dev/null 2>&1 \
		|| echo "note: install gitleaks to make the hook effective (CI gates on it regardless)"
	@echo "Git hooks path set to .githooks — pre-commit secret scan active."

# Pattern targets are deliberately absent: `%` is a literal filename in .PHONY, so listing
# `deploy-%` there did nothing. They are phony in practice because no such file is produced.
.PHONY: all help go_build optional-build admin-dashboard-build hosted-ui-build hosted-ui-test \
	deploy setup diff destroy synth publish outputs \
	lint go-lint go-fmt py-lint vulncheck test py-test itest itest-setup test-infra-destroy diagrams clean githooks \
	update-mcp-schema \
	$(TEST_SUBMODULES:%=%-test)
