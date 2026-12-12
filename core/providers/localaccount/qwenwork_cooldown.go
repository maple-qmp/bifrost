package localaccount

import (
	"sync"
	"time"
)

const (
	defaultQwenWorkModelCooldown = 60 * time.Second
	minQwenWorkModelCooldown     = time.Second
	cooldownSweepThreshold       = 128
)

type qwenWorkCooldownKey struct {
	identity string
	model    string
}

// QwenWorkCooldownTracker tracks per-(account, model) 429 cooldowns without
// marking the entire account quota-exhausted.
type QwenWorkCooldownTracker struct {
	mu         sync.RWMutex
	defaultDur time.Duration
	now        func() time.Time
	entries    map[qwenWorkCooldownKey]time.Time
}

// NewQwenWorkCooldownTracker constructs a model-level cooldown tracker.
// If defaultDur <= 0, it defaults to 60s; positive durations below 1s clamp to 1s.
func NewQwenWorkCooldownTracker(defaultDur time.Duration) *QwenWorkCooldownTracker {
	if defaultDur <= 0 {
		defaultDur = defaultQwenWorkModelCooldown
	} else if defaultDur < minQwenWorkModelCooldown {
		defaultDur = minQwenWorkModelCooldown
	}
	return &QwenWorkCooldownTracker{
		defaultDur: defaultDur,
		now:        time.Now,
		entries:    make(map[qwenWorkCooldownKey]time.Time),
	}
}

// Note records a 429 cooldown for (identity, model) and returns the effective expiry.
// When dur <= 0, the tracker's default duration is used. Positive durations below 1s
// clamp to 1s. A shorter duration never shortens an active longer cooldown.
func (t *QwenWorkCooldownTracker) Note(identity, model string, dur time.Duration) time.Time {
	if dur <= 0 {
		dur = t.defaultDur
	} else if dur < minQwenWorkModelCooldown {
		dur = minQwenWorkModelCooldown
	}
	now := t.now()
	until := now.Add(dur)
	key := qwenWorkCooldownKey{identity: identity, model: model}

	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) >= cooldownSweepThreshold {
		t.sweepExpiredLocked(now)
	}
	if existing, ok := t.entries[key]; ok && existing.After(until) {
		return existing
	}
	t.entries[key] = until
	return until
}

// IsCooling reports whether (identity, model) is currently in cooldown and the remaining duration.
func (t *QwenWorkCooldownTracker) IsCooling(identity, model string) (bool, time.Duration) {
	now := t.now()
	key := qwenWorkCooldownKey{identity: identity, model: model}

	t.mu.RLock()
	until, ok := t.entries[key]
	t.mu.RUnlock()
	if !ok {
		return false, 0
	}
	if !until.After(now) {
		t.mu.Lock()
		if cur, exists := t.entries[key]; exists && !cur.After(now) {
			delete(t.entries, key)
		}
		t.mu.Unlock()
		return false, 0
	}
	return true, until.Sub(now)
}

// Clear removes the cooldown entry for a specific (identity, model).
func (t *QwenWorkCooldownTracker) Clear(identity, model string) {
	t.mu.Lock()
	delete(t.entries, qwenWorkCooldownKey{identity: identity, model: model})
	t.mu.Unlock()
}

// ClearAccount removes all cooldown entries belonging to identity.
func (t *QwenWorkCooldownTracker) ClearAccount(identity string) {
	t.mu.Lock()
	for k := range t.entries {
		if k.identity == identity {
			delete(t.entries, k)
		}
	}
	t.mu.Unlock()
}

// CoolingModels returns a snapshot of active cooldown remaining durations for identity.
func (t *QwenWorkCooldownTracker) CoolingModels(identity string) map[string]time.Duration {
	now := t.now()
	t.mu.RLock()
	var out map[string]time.Duration
	for k, until := range t.entries {
		if k.identity == identity && until.After(now) {
			if out == nil {
				out = make(map[string]time.Duration)
			}
			out[k.model] = until.Sub(now)
		}
	}
	t.mu.RUnlock()
	return out
}

func (t *QwenWorkCooldownTracker) sweepExpiredLocked(now time.Time) {
	for k, until := range t.entries {
		if !until.After(now) {
			delete(t.entries, k)
		}
	}
}
