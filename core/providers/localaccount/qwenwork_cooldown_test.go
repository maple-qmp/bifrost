package localaccount

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestQwenWorkCooldownIsolationAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tracker := NewQwenWorkCooldownTracker(0)
	tracker.now = func() time.Time { return now }

	// Default duration is 60s when dur <= 0.
	until := tracker.Note("acct-a", "qwen3.8-max", 0)
	require.Equal(t, now.Add(60*time.Second), until)

	cooling, rem := tracker.IsCooling("acct-a", "qwen3.8-max")
	require.True(t, cooling)
	require.Equal(t, 60*time.Second, rem)

	// Other models on same account and same model on another account are unaffected.
	cooling, rem = tracker.IsCooling("acct-a", "qwork-auto")
	require.False(t, cooling)
	require.Zero(t, rem)

	cooling, rem = tracker.IsCooling("acct-b", "qwen3.8-max")
	require.False(t, cooling)
	require.Zero(t, rem)

	// Advance clock by 30s: still cooling with 30s left.
	now = now.Add(30 * time.Second)
	cooling, rem = tracker.IsCooling("acct-a", "qwen3.8-max")
	require.True(t, cooling)
	require.Equal(t, 30*time.Second, rem)

	// A shorter duplicate 429 must not shorten an existing longer cooldown.
	until = tracker.Note("acct-a", "qwen3.8-max", 10*time.Second)
	require.Equal(t, now.Add(30*time.Second), until)
	cooling, rem = tracker.IsCooling("acct-a", "qwen3.8-max")
	require.True(t, cooling)
	require.Equal(t, 30*time.Second, rem)

	// A longer Retry-After extends the cooldown.
	until = tracker.Note("acct-a", "qwen3.8-max", 90*time.Second)
	require.Equal(t, now.Add(90*time.Second), until)
	cooling, rem = tracker.IsCooling("acct-a", "qwen3.8-max")
	require.True(t, cooling)
	require.Equal(t, 90*time.Second, rem)

	// Advance past expiry: cooldown clears automatically.
	now = now.Add(90 * time.Second)
	cooling, rem = tracker.IsCooling("acct-a", "qwen3.8-max")
	require.False(t, cooling)
	require.Zero(t, rem)
}

func TestQwenWorkCooldownMinimumClampAndClear(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tracker := NewQwenWorkCooldownTracker(100 * time.Millisecond)
	tracker.now = func() time.Time { return now }

	// Configurable default clamps to minimum 1s.
	until := tracker.Note("acct-a", "m1", 0)
	require.Equal(t, now.Add(time.Second), until)

	tracker.Note("acct-a", "m2", 5*time.Second)
	tracker.Note("acct-b", "m1", 10*time.Second)

	active := tracker.CoolingModels("acct-a")
	require.Len(t, active, 2)
	require.Equal(t, time.Second, active["m1"])
	require.Equal(t, 5*time.Second, active["m2"])

	// Clear single model.
	tracker.Clear("acct-a", "m1")
	cooling, _ := tracker.IsCooling("acct-a", "m1")
	require.False(t, cooling)
	cooling, _ = tracker.IsCooling("acct-a", "m2")
	require.True(t, cooling)

	// Clear entire account leaves other accounts intact.
	tracker.ClearAccount("acct-a")
	require.Empty(t, tracker.CoolingModels("acct-a"))
	cooling, _ = tracker.IsCooling("acct-b", "m1")
	require.True(t, cooling)
}

func TestQwenWorkCooldownBoundedSweep(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	tracker := NewQwenWorkCooldownTracker(5 * time.Second)
	tracker.now = func() time.Time { return now }

	for i := 0; i < 300; i++ {
		tracker.Note("acct-sweep", fmt.Sprintf("model-%03d", i), 2*time.Second)
	}
	now = now.Add(10 * time.Second)
	// Recording one new entry sweeps expired entries so the map stays bounded.
	tracker.Note("acct-sweep", "fresh-model", 30*time.Second)

	tracker.mu.RLock()
	entryCount := len(tracker.entries)
	tracker.mu.RUnlock()
	require.Equal(t, 1, entryCount)
}

func TestQwenWorkCooldownConcurrentRace(t *testing.T) {
	tracker := NewQwenWorkCooldownTracker(5 * time.Second)
	const workers = 16
	const iters = 100
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func(gid int) {
			defer wg.Done()
			id := fmt.Sprintf("acct-%d", gid%4)
			for i := 0; i < iters; i++ {
				model := fmt.Sprintf("model-%d", i%5)
				tracker.Note(id, model, time.Duration((i%3)+1)*time.Second)
				_, _ = tracker.IsCooling(id, model)
				_ = tracker.CoolingModels(id)
				if i%10 == 0 {
					tracker.Clear(id, model)
				}
			}
		}(g)
	}
	wg.Wait()
}
