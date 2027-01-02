package oar

import (
	"context"
	"math"
	"testing"
)

// Cost goes by the list prices: a cache read at its family's part of the
// input price, Haiku dearer when the whole prompt is over 100,000 tokens.
func TestCost(t *testing.T) {
	for _, c := range []struct {
		name, model string
		u           Usage
		want        float64
	}{
		{"opus cache read", "claude-opus-5-6", Usage{CacheRead: 1_000_000}, 0.20},
		{"sonnet cache read", "claude-sonnet-5-6", Usage{CacheRead: 1_000_000}, 0.10},
		{"haiku cache read", "claude-haiku-5-5", Usage{CacheRead: 100_000}, 0.001},
		{"haiku long cache read", "claude-haiku-5-5", Usage{CacheRead: 200_000}, 0.01},
		{"haiku at 100k", "claude-haiku-5-5", Usage{In: 40_000, CacheRead: 50_000, CacheWrite: 10_000, Out: 1000}, 0.00625},
		{"haiku over 100k", "claude-haiku-5-5", Usage{In: 40_001, CacheRead: 50_000, CacheWrite: 10_000, Out: 1000}, 0.0312505},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Cost(c.model, c.u); math.Abs(got-c.want) > 1e-9 {
				t.Errorf("cost %v, want %v", got, c.want)
			}
		})
	}
}

// Each call is priced on its own: two short prompts do not make a long one.
func TestSessionCostPerCall(t *testing.T) {
	first, second := says("one"), says("two")
	first.Usage, second.Usage = Usage{In: 60_000}, Usage{In: 60_000}
	s, err := Open(context.Background(), Config{Dir: t.TempDir(), Model: "claude-haiku-5-5", Client: &fakeModel{steps: []Response{first, second}}})
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.Turn(context.Background(), "go", nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.Cost(); s.Usage().In != 120_000 || math.Abs(got-0.012) > 1e-9 {
		t.Errorf("cost %v of %+v, want 0.012", got, s.Usage())
	}
}
