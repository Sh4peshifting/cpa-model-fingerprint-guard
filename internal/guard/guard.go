package guard

import (
	"context"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"sync"
	"time"
)

type job struct {
	Probe
	reason   string
	trigger  Trigger
	revision uint64
	cancel   context.CancelFunc
	skipped  bool
}

type requestActivity struct {
	auths  map[string]struct{}
	failed map[string]struct{}
	done   time.Time
}

type failureWindow struct {
	first Trigger
	last  time.Time
	count int
}

type Guard struct {
	mu            sync.Mutex
	inventoryMu   sync.Mutex
	wg            sync.WaitGroup
	host          Host
	detector      Detector
	path          string
	now           func() time.Time
	jitter        func(int) time.Duration
	ctx           context.Context
	cancel        context.CancelFunc
	wake          chan struct{}
	state         state
	inventory     map[string]Auth
	active        map[string]int
	requests      map[string]*requestActivity
	correlations  map[string]*requestActivity
	failures      map[string]failureWindow
	running       map[string]*job
	pauses        map[string]time.Time
	overloads     map[string]int
	nextScan      time.Time
	nextInventory time.Time
	dirty         bool
	storageErr    bool
	listErr       bool
}

func Open(path string, initial Config, host Host, detector Detector) (*Guard, error) {
	var err error
	if path, err = filepath.Abs(path); err != nil {
		return nil, err
	}
	state, err := loadState(path, initial)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	watchUntil := time.Now().UTC().Add(seconds(state.Config.IdleSeconds))
	for _, a := range state.Auths {
		a.WatchUntil = watchUntil
	}
	return &Guard{
		host: host, detector: detector, path: path, now: time.Now, jitter: randomDelay,
		ctx: ctx, cancel: cancel, wake: make(chan struct{}, 1), state: state,
		inventory: map[string]Auth{}, active: map[string]int{}, requests: map[string]*requestActivity{},
		failures: map[string]failureWindow{}, running: map[string]*job{},
		correlations: map[string]*requestActivity{},
		pauses:       map[string]time.Time{}, overloads: map[string]int{},
	}, nil
}

func randomDelay(max int) time.Duration {
	if max == 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(seconds(max)) + 1))
}

func (g *Guard) Start() {
	g.wg.Go(g.loop)
}

func (g *Guard) Close() {
	g.cancel()
	g.wg.Wait()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.dirty {
		g.save()
	}
}

func (g *Guard) signal() {
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// RefreshInventory cancels probes whose host capabilities may have changed
// and schedules a new inventory scan without resetting quarantine or history.
func (g *Guard) RefreshInventory() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, j := range g.running {
		j.cancel()
	}
	for id, auth := range g.inventory {
		auth.Probeable = false
		g.inventory[id] = auth
	}
	g.nextInventory = time.Time{}
	g.signal()
}

// save runs with mu held. Failed writes leave in-memory quarantine enforced.
func (g *Guard) save() error {
	err := saveState(g.path, g.state)
	g.storageErr = err != nil
	g.dirty = err != nil
	return err
}

func (g *Guard) Isolated(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.state.Auths[id]
	return s != nil && s.Isolated
}

// Begin returns false when the selected credential must be skipped. One request
// can attempt several credentials, so all observed IDs remain active until its
// terminal event arrives.
func (g *Guard) Begin(request, id string, correlations ...string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	s := g.state.Auths[id]
	if g.ctx.Err() != nil {
		return true
	}
	if s != nil && s.Isolated {
		return false
	}
	if id == "" || request == "" {
		return true
	}
	r := g.requests[request]
	if r == nil {
		r = &requestActivity{auths: map[string]struct{}{}}
		g.requests[request] = r
	}
	for _, correlation := range correlations {
		if correlation != "" {
			g.correlations[correlation] = r
		}
	}
	if _, seen := r.auths[id]; seen {
		return true
	}
	r.auths[id] = struct{}{}
	g.active[id]++
	if s != nil {
		s.LastBusiness = g.now().UTC()
		g.dirty = true
	}
	if j := g.running[id]; j != nil && j.reason == "idle" {
		j.cancel()
	}
	return true
}

// SingleAuth returns the only credential observed after selection for this execution.
func (g *Guard) SingleAuth(request string) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.requests[request]
	if r != nil && len(r.auths) == 1 {
		for id := range r.auths {
			return id
		}
	}
	return ""
}

func (g *Guard) Complete(request string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.requests[request]
	if r == nil || !r.done.IsZero() {
		return
	}
	r.done = g.now().UTC()
	for id := range r.auths {
		if g.active[id] > 1 {
			g.active[id]--
		} else {
			delete(g.active, id)
		}
		if s := g.state.Auths[id]; s != nil {
			s.LastBusiness = r.done
			g.dirty = true
		}
	}
}

func (g *Guard) loop() {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for g.ctx.Err() == nil {
		g.step()
		select {
		case <-g.ctx.Done():
		case <-g.wake:
		case <-ticker.C:
		}
	}
}

func (g *Guard) step() {
	now := g.now().UTC()
	g.refreshInventory(now)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ctx.Err() != nil {
		return
	}
	scan := !now.Before(g.nextScan)
	if scan {
		g.nextScan = now.Add(seconds(g.state.Config.ScanSeconds))
	}
	g.schedule(now, scan && !g.listErr)
	if g.dirty {
		g.save()
	}
}

func (g *Guard) refreshInventory(now time.Time) {
	g.inventoryMu.Lock()
	defer g.inventoryMu.Unlock()
	g.mu.Lock()
	if now.Before(g.nextInventory) || g.ctx.Err() != nil {
		g.mu.Unlock()
		return
	}
	next := now.Add(time.Second)
	g.nextInventory = next
	g.mu.Unlock()

	ctx, cancel := context.WithTimeout(g.ctx, 10*time.Second)
	defer cancel()
	auths, err := g.host.List(ctx)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nextInventory != next || g.ctx.Err() != nil {
		return
	}
	g.listErr = err != nil
	if err == nil {
		g.reconcile(now, auths)
	}
}

// SyncSelectedAuth fills the short gap between CPA routing a new or reenabled
// credential and the next inventory poll. It runs before recording the attempt.
func (g *Guard) SyncSelectedAuth(id, index string) {
	host, canLookup := g.host.(interface {
		LookupAuth(context.Context, string, string) (Auth, error)
	})
	if !canLookup || id == "" || index == "" {
		return
	}
	g.mu.Lock()
	auth, known := g.inventory[id]
	g.mu.Unlock()
	if known && !auth.Disabled {
		return
	}

	g.inventoryMu.Lock()
	defer g.inventoryMu.Unlock()
	g.mu.Lock()
	auth, known = g.inventory[id]
	inventory := g.nextInventory
	g.mu.Unlock()
	if known && !auth.Disabled {
		return
	}
	ctx, cancel := context.WithTimeout(g.ctx, time.Second)
	defer cancel()
	auth, err := host.LookupAuth(ctx, id, index)
	if err != nil || auth.ID != id || auth.Disabled {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.nextInventory == inventory && g.ctx.Err() == nil {
		g.updateAuth(g.now().UTC(), auth)
		g.inventory[id] = auth
	}
}

func (g *Guard) updateAuth(now time.Time, a Auth) {
	s := g.state.Auths[a.ID]
	if s == nil {
		s = &AuthState{}
		g.state.Auths[a.ID] = s
	}
	old, known := g.inventory[a.ID]
	if s.Version == a.Version && !s.WatchUntil.IsZero() && (!known || old.Disabled == a.Disabled) {
		return
	}
	if j := g.running[a.ID]; j != nil {
		j.cancel()
	}
	delete(g.failures, a.ID)
	s.Version = a.Version
	s.Consecutive, s.GatewayFailures = 0, 0
	s.WatchUntil = now.Add(seconds(g.state.Config.IdleSeconds))
	g.dirty = true
}

func (g *Guard) reconcile(now time.Time, auths []Auth) {
	cfg := g.state.Config
	inventory := make(map[string]Auth, len(auths))
	for _, a := range auths {
		if a.ID == "" {
			continue
		}
		inventory[a.ID] = a
		g.updateAuth(now, a)
	}
	for id, s := range g.state.Auths {
		if _, present := inventory[id]; present {
			continue
		}
		if j := g.running[id]; j != nil {
			j.cancel()
		}
		// Keep unresolved quarantine through temporary omissions from the host list.
		if !s.Isolated && (s.Abnormal == nil || !s.Abnormal.PluginDisabled) {
			delete(g.state.Auths, id)
			delete(g.failures, id)
			g.dirty = true
		}
	}
	g.inventory = inventory
	for id, r := range g.requests {
		if !r.done.IsZero() && now.Sub(r.done) > 10*time.Minute {
			delete(g.requests, id)
		}
	}
	for key, r := range g.correlations {
		if !r.done.IsZero() && now.Sub(r.done) > 10*time.Minute {
			delete(g.correlations, key)
		}
	}
	for id, window := range g.failures {
		if now.Sub(window.last) > max(time.Minute, seconds(cfg.DedupeSeconds)*2) {
			delete(g.failures, id)
		}
	}
	for key, until := range g.pauses {
		if !now.Before(until) {
			delete(g.pauses, key)
		}
	}
}

var (
	ErrUnknownAuth   = errors.New("认证文件不存在")
	ErrUnavailable   = errors.New("当前认证或操作不可用")
	ErrNoQueuedProbe = errors.New("该认证没有可取消的检测任务")
	ErrConflict      = errors.New("配置已变更，请刷新后重试")
)
