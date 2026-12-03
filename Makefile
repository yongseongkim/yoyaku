.PHONY: test test-decision test-scenarios vet check-js verify check run setup
GO := $(if $(wildcard .local-go/go/bin/go),$(CURDIR)/.local-go/go/bin/go,go)
export GOCACHE := $(CURDIR)/.local-go/cache
export GOMODCACHE := $(CURDIR)/.local-go/pkg/mod
export GOPATH := $(CURDIR)/.local-go/gopath
export GOTOOLCHAIN := local
test:
	$(GO) test -race -count=1 ./...
test-decision:
	$(GO) test -race ./internal/decision
	$(GO) test -race ./internal/interpreter -run 'Test(DecisionStreams|Syllables|IncompleteCondition|PrefixCommit|Correction|InvalidLabel)' -v
test-scenarios:
	$(GO) test -race ./internal/scenario
	$(GO) test -race ./internal/interpreter -run TestAllReservationDialoguesThroughGo -v
vet:
	$(GO) vet ./...
check-js:
	for f in public/*.js public/*.mjs; do node --check "$$f"; done
	node --test public/audio_test.mjs
verify:
	./yoyaku verify
check: vet test check-js verify
run:
	./yoyaku serve
setup:
	./yoyaku setup
