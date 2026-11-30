package keypool

import (
	"testing"
	"time"
)

func TestRoundRobinDistributesAcrossConcurrentRequests(t *testing.T) {
	pool := New()
	keys := []string{"key-1", "key-2", "key-3"}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	got := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		ordered := pool.SelectOrdered("gemini", "gemini-2.5-flash", StrategyRoundRobin, keys, now)
		if len(ordered) != 3 {
			t.Fatalf("expected 3 keys, got %d", len(ordered))
		}
		got = append(got, ordered[0].Key)
	}

	want := []string{"key-1", "key-2", "key-3", "key-1", "key-2", "key-3"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("pick %d: got %s, want %s", i, got[i], want[i])
		}
	}
}

func TestSkipsRateLimitedDailyExhaustedAndInvalidKeys(t *testing.T) {
	pool := New()
	keys := []string{"key-1", "key-2", "key-3", "key-4"}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	pool.MarkRateLimited("gemini", "key-1", 45*time.Second, now)
	pool.MarkDailyExhausted("gemini", "key-2", "gemini-2.5-flash", now)
	pool.MarkInvalid("gemini", "key-3", 15*time.Minute, now)

	// On primary model: key-4 is healthy, key-1 is cooling, key-2 & key-3 are degraded
	ordered := pool.SelectOrdered("gemini", "gemini-2.5-flash", StrategyFailover, keys, now.Add(time.Second))
	if ordered[0].Key != "key-4" || ordered[0].Cooling || ordered[0].Degraded {
		t.Fatalf("expected key-4 healthy first, got %+v", ordered[0])
	}
	if ordered[1].Key != "key-1" || !ordered[1].Cooling {
		t.Fatalf("expected key-1 cooling second, got %+v", ordered[1])
	}
	if !ordered[2].Degraded || !ordered[3].Degraded {
		t.Fatalf("expected key-2 & key-3 degraded, got %+v", ordered[2:])
	}

	// On sibling Gemini model: key-2 is still healthy because RPD is tracked per model!
	sibling := pool.SelectOrdered("gemini", "gemini-2.5-flash-lite", StrategyFailover, keys, now.Add(time.Second))
	if sibling[0].Key != "key-2" || sibling[0].Degraded {
		t.Fatalf("expected key-2 healthy on sibling model, got %+v", sibling[0])
	}
	if sibling[1].Key != "key-4" || sibling[1].Degraded {
		t.Fatalf("expected key-4 healthy on sibling model, got %+v", sibling[1])
	}
}

func TestLeastUsedBalancesActiveInFlightRequests(t *testing.T) {
	pool := New()
	keys := []string{"key-1", "key-2", "key-3"}
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	pool.Acquire("gemini", "key-1", now)
	pool.Acquire("gemini", "key-1", now)
	pool.Acquire("gemini", "key-2", now)

	ordered := pool.SelectOrdered("gemini", "gemini-2.5-flash", StrategyLeastUsed, keys, now.Add(time.Second))
	if ordered[0].Key != "key-3" {
		t.Fatalf("expected key-3 (0 in-flight) first, got %s", ordered[0].Key)
	}
	if ordered[1].Key != "key-2" {
		t.Fatalf("expected key-2 (1 in-flight) second, got %s", ordered[1].Key)
	}
	if ordered[2].Key != "key-1" {
		t.Fatalf("expected key-1 (2 in-flight) third, got %s", ordered[2].Key)
	}
}

