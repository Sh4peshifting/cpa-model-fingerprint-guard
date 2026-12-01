package guard

import (
	"maps"
	"slices"
	"strings"
	"time"
)

type AuthView struct {
	Auth
	AuthState
	Policy      Policy    `json:"policy"`
	Running     bool      `json:"running"`
	CanCancel   bool      `json:"can_cancel"`
	Active      int       `json:"active"`
	NextRecheck time.Time `json:"next_recheck,omitzero"`
	NextProbe   time.Time `json:"next_probe,omitzero"`
}

type View struct {
	Revision       uint64     `json:"revision"`
	Config         Config     `json:"config"`
	Auths          []AuthView `json:"auths"`
	History        []Record   `json:"history"`
	Models         []string   `json:"models"`
	StorageError   bool       `json:"storage_error"`
	InventoryError bool       `json:"inventory_error"`
	OverloadUntil  time.Time  `json:"overload_until,omitzero"`
}

func (g *Guard) View() View {
	g.mu.Lock()
	defer g.mu.Unlock()
	v := View{
		Config: g.state.Config, Revision: g.state.Revision,
		Auths: make([]AuthView, 0, len(g.inventory)), History: append([]Record{}, g.state.History...),
		Models:       g.detector.Models(),
		StorageError: g.storageErr, InventoryError: g.listErr, OverloadUntil: g.pauses[""],
	}
	for id, a := range g.inventory {
		s := g.state.Auths[id]
		p := g.state.Config.Policy(id, a.Provider)
		var due time.Time
		if s.Pending != "" {
			due = s.probeDue(a)
			for _, wait := range []time.Time{g.pauses[""], g.pauses[a.Provider]} {
				if wait.After(due) {
					due = wait
				}
			}
		}
		nextRecheck := mismatchRecheckDue(a, s, p, g.state.Config)
		j := g.running[id]
		v.Auths = append(v.Auths, AuthView{
			Auth: a, AuthState: *s, Policy: p, Running: j != nil && !j.skipped, Active: g.active[id],
			CanCancel:   cancellableRound(s, nextRecheck, g.now()) != "",
			NextRecheck: nextRecheck,
			NextProbe:   due,
		})
	}
	slices.SortFunc(v.Auths, func(a, b AuthView) int {
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	slices.Reverse(v.History)
	return v
}

func (g *Guard) UpdateConfig(revision uint64, cfg Config) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.updateConfig(revision, cfg)
}

func (g *Guard) UpdateAuths(revision uint64, overrides map[string]Override) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	cfg := g.state.Config
	cfg.Auths = make(map[string]Override, len(cfg.Auths)+len(overrides))
	for id, ov := range g.state.Config.Auths {
		cfg.Auths[id] = ov
	}
	for id, ov := range overrides {
		if _, known := g.inventory[id]; !known {
			return ErrUnknownAuth
		}
		if ov == (Override{}) {
			delete(cfg.Auths, id)
		} else {
			cfg.Auths[id] = ov
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	return g.updateConfig(revision, cfg)
}

func (g *Guard) updateConfig(revision uint64, cfg Config) error {
	if revision != g.state.Revision {
		return ErrConflict
	}
	next := g.state
	next.Config = cfg
	next.Revision++
	oldInterval := seconds(g.state.Config.GatewayRecheckSeconds)
	if interval := seconds(cfg.GatewayRecheckSeconds); interval != oldInterval {
		next.Auths = maps.Clone(g.state.Auths)
		for id, a := range next.Auths {
			anchor := a.LastCheck
			if a.GatewaySkippedAt.After(anchor) {
				anchor = a.GatewaySkippedAt
			}
			if a.Pending == gatewayRecheck && a.Due.Equal(anchor.Add(oldInterval)) {
				updated := *a
				updated.Due = anchor.Add(interval)
				next.Auths[id] = &updated
			}
		}
	}
	// A failed configuration write does not change the active configuration.
	if err := saveState(g.path, next); err != nil {
		g.storageErr = true
		return err
	}
	g.state = next
	g.storageErr, g.dirty = false, false
	for _, j := range g.running {
		j.cancel()
	}
	clear(g.failures)
	for _, s := range g.state.Auths {
		s.Consecutive = 0
	}
	g.dirty = true
	g.nextScan = time.Time{}
	g.signal()
	return nil
}

func (g *Guard) Act(action, id string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, known := g.inventory[id]
	if !known {
		return ErrUnknownAuth
	}
	s := g.state.Auths[id]
	p := g.state.Config.Policy(id, a.Provider)
	now := g.now().UTC()
	if a.Disabled && action != "release" && action != "cancel" {
		return ErrUnavailable
	}
	switch action {
	case "check":
		if !p.Enabled || !a.Probeable {
			return ErrUnavailable
		}
		if s.Pending == "error" || g.running[id] != nil && (s.Pending == "manual" || s.Pending == "confirm") {
			return nil
		}
		previous := *s
		if s.Pending != "manual" {
			s.ManualFrom = s.Pending
			if s.Pending == "" && !mismatchRecheckDue(a, s, p, g.state.Config).IsZero() {
				s.ManualFrom = mismatchRecheck
			}
		}
		s.Pending, s.Due, s.Retries, s.GatewayFailures = "manual", now, 0, 0
		if err := g.save(); err != nil {
			*s = previous
			return err
		}
		if j := g.running[id]; j != nil {
			j.cancel()
		}
		g.signal()
		return nil
	case "cancel":
		round := cancellableRound(s, mismatchRecheckDue(a, s, p, g.state.Config), now)
		if round == "" {
			return ErrNoQueuedProbe
		}
		previous := *s
		s.Pending, s.Due, s.ManualFrom = "", time.Time{}, ""
		s.Retries, s.Consecutive, s.GatewayFailures = 0, 0, 0
		s.Held = s.Isolated
		switch round {
		case "idle":
			s.IdleSkippedAt = now
		case mismatchRecheck:
			s.RecheckSkippedAt = now
		case gatewayRecheck:
			g.queueGatewayRecheck(now, s)
			s.GatewaySkippedAt = now
		case "error", "confirm":
			if s.Trigger.isBusiness() && s.Abnormal == nil {
				g.release(s)
			}
		}
		if err := g.save(); err != nil {
			*s = previous
			return err
		}
		delete(g.failures, id)
		if j := g.running[id]; j != nil {
			j.skipped = true
			j.cancel()
		}
		g.signal()
		return nil
	case "isolate":
		if s.Isolated {
			return nil
		}
		if j := g.running[id]; j != nil {
			j.cancel()
		}
		s.Isolated, s.Held = true, true
		s.Pending, s.Due = "", time.Time{}
		s.ManualFrom = ""
		s.Trigger = Trigger{Reason: "manual", At: now}
	case "release":
		if j := g.running[id]; j != nil {
			j.cancel()
		}
		g.release(s)
	default:
		return ErrUnavailable
	}
	g.signal()
	return g.save()
}

func cancellableRound(s *AuthState, nextRecheck, now time.Time) string {
	switch s.Pending {
	case "":
		if !nextRecheck.IsZero() && (s.RecheckSkippedAt.IsZero() || !now.Before(nextRecheck)) {
			return mismatchRecheck
		}
	case gatewayRecheck:
		if s.GatewaySkippedAt.IsZero() || !now.Before(s.Due) {
			return gatewayRecheck
		}
	case "manual":
		if s.ManualFrom != "" {
			return s.ManualFrom
		}
		return "manual"
	default:
		return s.Pending
	}
	return ""
}
