.PHONY: check workflow-security test-python vet test test-browser public-safety-test public-safety-scan verify staging-build

# Everything the test workflow runs, in the same order.
check: workflow-security test-python vet test test-browser

workflow-security:
	./scripts/check-workflow-security.sh

# Unit tests for the Python SDK, the supervised investigation adapter and the
# supervised issue dispatcher.
test-python:
	PYTHONPATH=sdk/python python3 -m unittest discover -s sdk/python/tests -v
	python3 -m unittest discover -s scripts -p 'test_investigation.py' -v
	PYTHONPATH=scripts python3 -m unittest discover -s deploy/investigator -v

vet:
	go vet ./...

# The store tests use the database named by WERKT_TEST_DATABASE_URL.
test:
	go test ./... -count=1

# The workspace browser contract needs a google-chrome binary on PATH.
test-browser:
	command -v google-chrome
	WERKT_BROWSER_TESTS=1 go test ./internal/httpapi -run TestWorkspaceBrowserKeyboardFocusAndResponsiveModality -count=1

public-safety-test:
	python3 -m unittest discover -s scripts -p 'test_public_safety.py' -v

# Scan every reachable commit (needs a full clone).
public-safety-scan:
	./scripts/check-public-safety.sh --history

# The checks the staging build runs before it builds.
verify: vet test test-browser public-safety-scan

# Build the immutable staging release into dist/. WERKT_EXPECTED_ENVIRONMENT
# and WERKT_EXPECTED_INSTANCE name the target the binary refuses to run outside.
staging-build:
	mkdir -p dist
	go build -trimpath \
		-ldflags "-X github.com/rvben/werkt/internal/config.TargetEnvironment=$$WERKT_EXPECTED_ENVIRONMENT -X github.com/rvben/werkt/internal/config.TargetInstance=$$WERKT_EXPECTED_INSTANCE" \
		-o dist/werkt ./cmd/werkt
	git rev-parse HEAD > dist/commit
	cp scripts/staging-smoke.sh dist/staging-smoke.sh
	chmod 0755 dist/werkt dist/staging-smoke.sh
	cd dist && sha256sum werkt > werkt.sha256
