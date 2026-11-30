package keypool

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	StrategyRoundRobin = "round_robin"
	StrategyLeastUsed  = "least_used"
	StrategyFailover   = "failover"

	DefaultCooldown        = 60 * time.Second
	DefaultInvalidDuration = 15 * time.Minute
	rpmWindow              = 60 * time.Second
)

// Selection describes one candidate API key ranked for execution.
type Selection struct {
	Key          string
	Fingerprint  string
	Index        int
	Cooling      bool
	Degraded     bool // daily-quota exhausted for this model or quarantined invalid
	WaitDuration time.Duration
}

type keyState struct {
	inFlight              int
	recentHits            []time.Time
	cooldownUntil         time.Time
	invalidUntil          time.Time
	dailyExhaustedByModel map[string]time.Time
	consecutiveErrors     int
	lastUsedAt            time.Time
}

// Pool coordinates API key rotation, rate-limit cooldowns, daily quota tracking,
// and invalid-key quarantine globally across all concurrent builder sessions.
type Pool struct {
	mu        sync.Mutex
	states    map[string]*keyState
	rrCursors map[string]int
}

var (
	globalOnce sync.Once
	globalPool *Pool
)

// Global returns the process-wide shared Pool singleton.
func Global() *Pool {
	globalOnce.Do(func() {
		globalPool = New()
	})
	return globalPool
}

// New creates an isolated Pool instance (primarily for unit tests).
func New() *Pool {
	return &Pool{
		states:    make(map[string]*keyState),
		rrCursors: make(map[string]int),
	}
}

// NormalizeStrategy clamps any strategy string to a valid rotation mode.
func NormalizeStrategy(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case StrategyLeastUsed:
		return StrategyLeastUsed
	case StrategyFailover:
		return StrategyFailover
	default:
		return StrategyRoundRobin
	}
}

// NormalizeKeys merges primary + pool keys into a clean, deduplicated slice preserving order.
func NormalizeKeys(primary string, pool []string) []string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(pool)+1)
	add := func(raw string) {
		k := strings.TrimSpace(raw)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	for _, k := range pool {
		add(k)
	}
	add(primary)
	return out
}

// Fingerprint returns a safe non-reversible 10-char digest for logging without exposing secrets.
func Fingerprint(scope, apiKey string) string {
	sum := sha256.Sum256([]byte(scope + "|" + apiKey))
	return hex.EncodeToString(sum[:])[:10]
}

// NextPacificMidnight computes the next 00:02 America/Los_Angeles (Google Gemini RPD reset).
func NextPacificMidnight(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		// Minimal container without tzdata: approximate PST (UTC-8)
		loc = time.FixedZone("PST", -8*3600)
	}
	localNow := now.In(loc)
	nextMidnight := time.Date(
		localNow.Year(), localNow.Month(), localNow.Day()+1,
		0, 2, 0, 0, loc,
	)
	if !nextMidnight.After(localNow) {
		nextMidnight = nextMidnight.Add(24 * time.Hour)
	}
	return nextMidnight
}

func (p *Pool) stateLocked(scope, apiKey string) *keyState {
	fp := Fingerprint(scope, apiKey)
	st, ok := p.states[fp]
	if !ok {
		st = &keyState{
			dailyExhaustedByModel: make(map[string]time.Time),
		}
		p.states[fp] = st
	}
	return st
}

func pruneHits(st *keyState, now time.Time) int {
	cutoff := now.Add(-rpmWindow)
	if len(st.recentHits) > 0 && st.recentHits[0].Before(cutoff) {
		kept := st.recentHits[:0]
		for _, ts := range st.recentHits {
			if !ts.Before(cutoff) {
				kept = append(kept, ts)
			}
		}
		st.recentHits = kept
	}
	return len(st.recentHits)
}

// SelectOrdered ranks all keys into:
//   1. Healthy keys ordered by rotation strategy (round_robin / least_used / failover)
//   2. Short-cooldown keys sorted by earliest recovery
//   3. Daily-exhausted or invalid keys last
func (p *Pool) SelectOrdered(scope, model, strategy string, keys []string, now time.Time) []Selection {
	clean := NormalizeKeys("", keys)
	if len(clean) == 0 {
		return nil
	}
	if len(clean) == 1 {
		p.mu.Lock()
		defer p.mu.Unlock()
		st := p.stateLocked(scope, clean[0])
		modelKey := strings.ToLower(strings.TrimSpace(model))
		dailyUntil := st.dailyExhaustedByModel[modelKey]
		isDegraded := st.invalidUntil.After(now) || dailyUntil.After(now)
		isCooling := !isDegraded && st.cooldownUntil.After(now)
		var wait time.Duration
		if isCooling {
			wait = st.cooldownUntil.Sub(now)
		} else if isDegraded {
			if st.invalidUntil.After(dailyUntil) {
				wait = st.invalidUntil.Sub(now)
			} else {
				wait = dailyUntil.Sub(now)
			}
		}
		return []Selection{{
			Key:          clean[0],
			Fingerprint:  Fingerprint(scope, clean[0]),
			Index:        0,
			Cooling:      isCooling,
			Degraded:     isDegraded,
			WaitDuration: wait,
		}}
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	strat := NormalizeStrategy(strategy)
	modelKey := strings.ToLower(strings.TrimSpace(model))

	type ranked struct {
		sel        Selection
		loadScore  int
		lastUsedAt time.Time
	}

	var healthy []ranked
	var cooling []ranked
	var degraded []ranked

	for idx, key := range clean {
		st := p.stateLocked(scope, key)
		rpm := pruneHits(st, now)
		dailyUntil := st.dailyExhaustedByModel[modelKey]
		isInvalid := st.invalidUntil.After(now)
		isDaily := dailyUntil.After(now)
		isCooling := st.cooldownUntil.After(now)

		sel := Selection{
			Key:         key,
			Fingerprint: Fingerprint(scope, key),
			Index:       idx,
		}

		if isInvalid || isDaily {
			sel.Degraded = true
			until := st.invalidUntil
			if dailyUntil.After(until) {
				until = dailyUntil
			}
			sel.WaitDuration = until.Sub(now)
			degraded = append(degraded, ranked{sel: sel})
		} else if isCooling {
			sel.Cooling = true
			sel.WaitDuration = st.cooldownUntil.Sub(now)
			cooling = append(cooling, ranked{sel: sel})
		} else {
			score := st.inFlight*1000 + rpm*10 + st.consecutiveErrors*5
			healthy = append(healthy, ranked{
				sel:        sel,
				loadScore:  score,
				lastUsedAt: st.lastUsedAt,
			})
		}
	}

	switch strat {
	case StrategyFailover:
		sort.Slice(healthy, func(i, j int) bool {
			return healthy[i].sel.Index < healthy[j].sel.Index
		})
	case StrategyLeastUsed:
		sort.Slice(healthy, func(i, j int) bool {
			if healthy[i].loadScore != healthy[j].loadScore {
				return healthy[i].loadScore < healthy[j].loadScore
			}
			if !healthy[i].lastUsedAt.Equal(healthy[j].lastUsedAt) {
				return healthy[i].lastUsedAt.Before(healthy[j].lastUsedAt)
			}
			return healthy[i].sel.Index < healthy[j].sel.Index
		})
	default: // StrategyRoundRobin
		cursorKey := scope + "|" + modelKey
		cursor := p.rrCursors[cursorKey]
		p.rrCursors[cursorKey] = (cursor + 1) % len(clean)
		n := len(clean)
		start := cursor % n
		sort.Slice(healthy, func(i, j int) bool {
			distI := (healthy[i].sel.Index - start + n) % n
			distJ := (healthy[j].sel.Index - start + n) % n
			return distI < distJ
		})
	}

	sort.Slice(cooling, func(i, j int) bool {
		if cooling[i].sel.WaitDuration != cooling[j].sel.WaitDuration {
			return cooling[i].sel.WaitDuration < cooling[j].sel.WaitDuration
		}
		return cooling[i].sel.Index < cooling[j].sel.Index
	})

	sort.Slice(degraded, func(i, j int) bool {
		if degraded[i].sel.WaitDuration != degraded[j].sel.WaitDuration {
			return degraded[i].sel.WaitDuration < degraded[j].sel.WaitDuration
		}
		return degraded[i].sel.Index < degraded[j].sel.Index
	})

	result := make([]Selection, 0, len(clean))
	for _, r := range healthy {
		result = append(result, r.sel)
	}
	for _, r := range cooling {
		result = append(result, r.sel)
	}
	for _, r := range degraded {
		result = append(result, r.sel)
	}
	return result
}

func (p *Pool) Acquire(scope, apiKey string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	st.inFlight++
	st.lastUsedAt = now
	st.recentHits = append(st.recentHits, now)
	pruneHits(st, now)
}

func (p *Pool) Release(scope, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	if st.inFlight > 0 {
		st.inFlight--
	}
}

func (p *Pool) MarkSuccess(scope, apiKey string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	st.consecutiveErrors = 0
	st.cooldownUntil = time.Time{}
	st.invalidUntil = time.Time{}
}

func (p *Pool) MarkRateLimited(scope, apiKey string, cooldown time.Duration, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	st.consecutiveErrors++
	if cooldown < 2*time.Second {
		cooldown = 2 * time.Second
	}
	until := now.Add(cooldown)
	if until.After(st.cooldownUntil) {
		st.cooldownUntil = until
	}
}

func (p *Pool) MarkDailyExhausted(scope, apiKey, model string, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	st.consecutiveErrors++
	modelKey := strings.ToLower(strings.TrimSpace(model))
	st.dailyExhaustedByModel[modelKey] = NextPacificMidnight(now)
}

func (p *Pool) MarkInvalid(scope, apiKey string, quarantine time.Duration, now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.stateLocked(scope, apiKey)
	st.consecutiveErrors++
	if quarantine <= 0 {
		quarantine = DefaultInvalidDuration
	}
	st.invalidUntil = now.Add(quarantine)
}

