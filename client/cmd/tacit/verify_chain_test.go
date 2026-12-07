package main

import (
	"context"
	"strings"
	"testing"

	"github.com/agent-sh/tacit/client/internal/modelrun"
)

// A batch that walks the chain keeps every route's cost and names the route
// that answered.
func TestVerifyBatchWalksTheChain(t *testing.T) {
	last := &modelrun.Route{Runner: "hermes", Provider: "third", Model: "chain-c"}
	r := &verifyRun{model: "chain-a", route: &modelrun.Route{Runner: "hermes", Provider: "first", Model: "chain-a"},
		fallback: "chain-b", fallbackRoute: &modelrun.Route{Runner: "hermes", Provider: "second", Model: "chain-b", Fallback: last}}
	var tried []string
	call := func(ctx context.Context, model, prompt, cwd string, budget float64) ([]verifyVerdict, string, float64, error) {
		tried = append(tried, model)
		if model != "chain-c" {
			return nil, "", 0.25, modelrun.ProviderFailure(429, "", "slow down")
		}
		return nil, "", 0.5, nil
	}
	_, label, cost, _, err := r.callBatch(context.Background(), call, "p")
	if err != nil || strings.Join(tried, " ") != "chain-a chain-b chain-c" || cost != 1.0 || !strings.Contains(label, "chain-c") {
		t.Fatalf("tried=%v cost=%v label=%q err=%v", tried, cost, label, err)
	}
	if r.fellBack != 1 || !strings.Contains(r.modelSummary(), "fell back, the last to hermes/third:chain-c") {
		t.Fatalf("summary %q", r.modelSummary())
	}
}
