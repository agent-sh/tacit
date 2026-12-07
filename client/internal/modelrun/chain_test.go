package modelrun

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestChainWalksOnQuota(t *testing.T) {
	usedUp.Clear()
	last := &Route{Runner: "hermes", Provider: "third", Model: "model-c"}
	middle := &Route{Runner: "hermes", Provider: "second", Model: "model-b", Fallback: last}
	head := Route{Runner: "hermes", Provider: "first", Model: "model-a"}
	var tried []string
	answer, err := runPlan(context.Background(), "curate", head, middle, "p", "s", func(ctx context.Context, role, model, prompt, sid string) (Result, error) {
		tried = append(tried, model)
		if model != "model-c" {
			return Result{}, ProviderFailure(0, "", "Provider said: HTTP 429: monthly limit exhausted")
		}
		return Result{Text: "ok"}, nil
	})
	if err != nil || answer.Text != "ok" || answer.Route.Provider != "third" || !slices.Equal(tried, []string{"model-a", "model-b", "model-c"}) {
		t.Fatalf("answer=%+v tried=%v err=%v", answer, tried, err)
	}

	// Two plans said they are used up: the next call goes straight to the third.
	tried = nil
	answer, err = runPlan(context.Background(), "curate", head, middle, "p", "s", func(ctx context.Context, role, model, prompt, sid string) (Result, error) {
		tried = append(tried, model)
		return Result{Text: "ok"}, nil
	})
	if err != nil || !slices.Equal(tried, []string{"model-c"}) || !UsedUp(head) {
		t.Fatalf("tried=%v err=%v", tried, err)
	}

	usedUp.Clear()
	tried = nil
	_, err = runPlan(context.Background(), "curate", head, middle, "p", "s", func(ctx context.Context, role, model, prompt, sid string) (Result, error) {
		tried = append(tried, model)
		return Result{}, ProviderFailure(429, "", "out")
	})
	var failure *Failure
	if !errors.As(err, &failure) || len(tried) != 3 || !strings.Contains(err.Error(), "first:model-a") {
		t.Fatalf("tried=%v err=%v", tried, err)
	}

	if UsedUp(head) {
		t.Fatal("a momentary throttle marked the plan used up")
	}
	tried = nil
	_, err = runPlan(context.Background(), "curate", head, middle, "p", "s", func(ctx context.Context, role, model, prompt, sid string) (Result, error) {
		tried = append(tried, model)
		return Result{}, ProviderFailure(400, "", "bad request")
	})
	if err == nil || len(tried) != 1 {
		t.Fatalf("a refused request moved on: %v", tried)
	}
}

func TestProviderRouteAndHermesQuota(t *testing.T) {
	r := Route{Runner: "hermes", Provider: "second", Model: "model-b"}
	args, err := Args(r)
	if err != nil || !slices.Equal(args, []string{"--provider", "second"}) {
		t.Fatal(args, err)
	}
	if err := Validate(Route{Runner: "claude", Provider: "second"}); err == nil {
		t.Fatal("a provider needs hermes")
	}
	if err := Validate(Route{Runner: "hermes", Fallback: &Route{Runner: "nope"}}); err == nil {
		t.Fatal("a bad fallback step passed")
	}
	_, err = parse("hermes", []byte(`{"type":"result","session_id":"x","exit_code":1,"text":"Rate-limited every attempt. Provider said: HTTP 429: monthly usage limit reached","error":"HTTP 429: monthly usage limit reached"}`))
	if !CanFallback(err) {
		t.Fatalf("a hermes quota error did not fall back: %v", err)
	}
	if !CanFallback(ProviderFailure(402, "", "out of credits")) {
		t.Fatal("402 did not fall back")
	}
}

func TestHermesFailureReadsTheProviderNotTheAnswer(t *testing.T) {
	kind := func(event string) string {
		_, err := parse("hermes", []byte(event))
		var f *Failure
		if !errors.As(err, &f) {
			t.Fatalf("no failure from %s: %v", event, err)
		}
		return f.Kind
	}
	// A partial answer that talks about a status is not the provider's word.
	if got := kind(`{"type":"result","exit_code":1,"text":"The handler returns HTTP 402 when"}`); got == "capacity" {
		t.Fatal("the model's text was read as a used-up plan")
	}
	if got := kind(`{"type":"result","exit_code":1,"text":"returns status 400. Provider said: HTTP 429: slow down"}`); got != "capacity" {
		t.Fatal(got)
	}
	if got := kind(`{"type":"result","exit_code":1,"text":"Provider said: Provider has been unresponsive (no response received)"}`); got != "unavailable" {
		t.Fatal(got)
	}
	if got := kind(`{"type":"result","exit_code":1,"text":"","error":"credentials or agent init failed"}`); got != "authentication" {
		t.Fatal(got)
	}
}

func TestOnlyAUsedUpPlanIsSkipped(t *testing.T) {
	usedUp.Clear()
	a := Route{Runner: "codex", Model: "m", Profile: "a"}
	b := Route{Runner: "codex", Model: "m", Profile: "b"}
	for _, throttle := range []string{"quota exceeded for requests per minute", "usage limit: resets in 2m", "quota hit, retry after 30 seconds"} {
		NoteFailure(a, ProviderFailure(429, "", throttle))
		if UsedUp(a) {
			t.Fatalf("%q marked the plan used up", throttle)
		}
	}
	NoteFailure(b, ProviderFailure(429, "", "daily quota exceeded; retry after 86400 seconds"))
	if !UsedUp(b) {
		t.Fatal("a day-long limit was taken for a throttle")
	}
	usedUp.Clear()
	NoteFailure(a, ProviderFailure(429, "", "monthly limit exhausted; resets at 2031-01-01 00:00"))
	if !UsedUp(a) || UsedUp(b) {
		t.Fatal("the mark must hold for that route alone")
	}
}

func TestProviderStaysWithHermes(t *testing.T) {
	t.Setenv("TACIT_CURATE_PROVIDER", "second")
	t.Setenv("TACIT_CURATE_RUNNER", "claude")
	r, err := Resolve("curate", "")
	if err != nil || r.Provider != "" {
		t.Fatal(r, err)
	}
}
