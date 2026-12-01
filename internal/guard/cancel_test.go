package guard

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// Some host callbacks can finish after their context has been cancelled.
type lateDetector struct{ *testDetector }

func (d lateDetector) Check(_ context.Context, p Probe) Result {
	d.start <- p
	<-d.done
	return d.result
}

func TestCancelQueuedAndRunningProbes(t *testing.T) {
	g, _, d, _ := setupGuard(t, Inconclusive)
	g.detector = lateDetector{d}
	finishProbe := sync.OnceFunc(func() { close(d.done) })
	t.Cleanup(finishProbe)
	g.state.Config.Default.Idle = false
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	g.step()
	nextProbe(t, d)
	if err := g.Act("check", "b"); err != nil {
		t.Fatal(err)
	}
	g.step()
	if err := g.Act("cancel", "a"); err != nil {
		t.Fatalf("cancel running probe = %v", err)
	}
	if err := g.Act("cancel", "b"); err != nil {
		t.Fatal(err)
	}
	if err := g.Act("cancel", "b"); !errors.Is(err, ErrNoQueuedProbe) {
		t.Fatalf("cancel missing probe = %v", err)
	}
	finishProbe()
	g.wg.Wait()
	g.step()
	view := g.View()
	for _, a := range view.Auths {
		if a.Running || a.CanCancel || a.Pending != "" || !a.LastCheck.IsZero() {
			t.Fatalf("cancelled probe still ran: %+v", a)
		}
	}
	if len(view.History) != 0 {
		t.Fatalf("history = %+v", view.History)
	}
}

func TestCancellingIdleProbeSkipsOnlyOneCycle(t *testing.T) {
	g, h, d, now := setupGuard(t, Match)
	*now = time.Now().UTC()
	cfg := &g.state.Config
	cfg.ScanSeconds, cfg.IntervalSeconds = 1, 60
	off := false
	cfg.Auths = map[string]Override{"b": {Enabled: &off}}
	s := g.state.Auths["a"]
	lastCheck := now.Add(-time.Hour)
	s.Pending, s.Due, s.LastCheck = "idle", now.Add(time.Second), lastCheck

	if err := g.Act("cancel", "a"); err != nil {
		t.Fatal(err)
	}
	g.Close()
	reopened, err := Open(g.path, DefaultConfig(), h, d)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.now = func() time.Time { return *now }
	due := now.Add(time.Minute)
	*now = due.Add(-time.Second)
	reopened.step()
	if a := reopened.View().Auths[0]; a.Pending != "" || a.Running || !a.LastCheck.Equal(lastCheck) {
		t.Fatalf("idle check ran before the next cycle: %+v", a)
	}
	close(d.done)
	*now = due
	reopened.step()
	if p := nextProbe(t, d); p.ID != "a" {
		t.Fatalf("next idle round tested the wrong target: %+v", p)
	}
	reopened.wg.Wait()
}

func TestLegacyCancelledRechecksRemainHeld(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		marker       func(*AuthState, time.Time)
	}{
		{"legacy mismatch", mismatchRecheck, func(a *AuthState, at time.Time) { a.LegacyRecheckSkippedAt = at }},
		{"legacy gateway", gatewayRecheck, func(a *AuthState, at time.Time) { a.LegacyGatewaySkippedAt = at }},
		{"rescheduled mismatch", mismatchRecheck, func(a *AuthState, at time.Time) { a.LegacyRescheduledMismatchAt = at }},
		{"rescheduled gateway", gatewayRecheck, func(a *AuthState, at time.Time) { a.LegacyRescheduledGatewayAt = at }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, h, d, now := setupGuard(t, Transient)
			cfg := &g.state.Config
			cfg.ScanSeconds, cfg.MismatchRecheckSeconds, cfg.GatewayRecheckSeconds = 1, 120, 180
			cfg.Default.Idle = false
			cfg.Default.Model, cfg.Default.Expect = "different-model", "different-reference"
			cfg.ExpectedModels["fixture"] = "fixture-reference"
			s := g.state.Auths["a"]
			lastCheck := now.Add(-time.Second)
			s.Isolated, s.Held, s.LastCheck = true, true, lastCheck
			s.Trigger = Trigger{Reason: "http_status", Model: "fixture", Status: 503, At: lastCheck}
			if tc.reason == mismatchRecheck {
				s.Abnormal = &Abnormal{Confirmed: lastCheck, RequestModel: "fixture", Expected: "fixture-reference"}
			}
			s.Pending, s.Due = tc.reason, now.Add(time.Second)
			tc.marker(s, *now)
			if err := g.save(); err != nil {
				t.Fatal(err)
			}
			g.Close()
			reopened, err := Open(g.path, DefaultConfig(), h, d)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			reopened.now = func() time.Time { return *now }

			assertHeld := func() {
				t.Helper()
				a := reopened.View().Auths[0]
				if a.Pending != "" || a.Running || !a.Isolated || !a.Held || a.CancelledRecheck != tc.reason ||
					!a.NextProbe.IsZero() || !a.NextRecheck.IsZero() {
					t.Fatalf("expected manual-only quarantine: %+v", a)
				}
			}
			*now = now.Add(24 * time.Hour)
			reopened.step()
			assertHeld()
			if len(reopened.View().History) != 0 || !reopened.View().Auths[0].LastCheck.Equal(lastCheck) {
				t.Fatal("the cancelled automatic recheck ran after restart")
			}

			d.result.HTTPStatus = 503
			close(d.done)
			if err := reopened.Act("check", "a"); err != nil {
				t.Fatal(err)
			}
			reopened.step()
			if p := nextProbe(t, d); p.ID != "a" || p.Model != "fixture" || p.Expected != "fixture-reference" {
				t.Fatalf("manual check changed the original recheck target: %+v", p)
			}
			reopened.wg.Wait()
			assertHeld()
			*now = now.Add(24 * time.Hour)
			reopened.step()
			assertHeld()

			d.result = Result{Status: Match}
			if err := reopened.Act("check", "a"); err != nil {
				t.Fatal(err)
			}
			reopened.step()
			nextProbe(t, d)
			reopened.wg.Wait()
			if a := reopened.View().Auths[0]; a.Isolated || a.Held || a.CancelledRecheck != "" {
				t.Fatalf("matching manual check left the auth quarantined: %+v", a)
			}
		})
	}
}

func TestCancelledAutomaticRechecksWaitForManualReview(t *testing.T) {
	for _, round := range []string{mismatchRecheck, gatewayRecheck} {
		for _, mode := range []string{"scheduled", "queued", "running", "manual override", "running override", "running manual"} {
			t.Run(round+"/"+mode, func(t *testing.T) {
				g, h, d, now := setupGuard(t, Match)
				g.detector = lateDetector{d}
				finishProbe := sync.OnceFunc(func() { close(d.done) })
				t.Cleanup(finishProbe)
				cfg := &g.state.Config
				cfg.ScanSeconds, cfg.MismatchRecheckSeconds, cfg.GatewayRecheckSeconds = 1, 120, 180
				cfg.Default.Idle = false
				cfg.Default.Model, cfg.Default.Expect = "other-model", "other-reference"
				cfg.ExpectedModels["fixture"] = "fixture-reference"
				if !g.Begin("in-flight", "a") {
					t.Fatal("failed to start business request")
				}
				s := g.state.Auths["a"]
				last := now.Add(-time.Second)
				if mode != "scheduled" {
					last = now.Add(-time.Hour)
					s.Pending, s.Due = round, *now
				} else if round == gatewayRecheck {
					s.Pending, s.Due = round, now.Add(time.Minute)
				}
				s.Isolated, s.Held, s.LastCheck = true, true, last
				s.Trigger = Trigger{Reason: "http_status", Model: "fixture", Status: 503, At: last}
				if round == mismatchRecheck {
					s.Abnormal = &Abnormal{Confirmed: last, Expected: "fixture-reference", RequestModel: "fixture"}
				}
				if mode == "running" || mode == "running override" {
					g.step()
					nextProbe(t, d)
				}
				if mode == "manual override" || mode == "running override" || mode == "running manual" {
					for range 2 {
						if err := g.Act("check", "a"); err != nil {
							t.Fatal(err)
						}
					}
					if s.Pending != "manual" || s.ManualFrom != round {
						t.Fatalf("manual request lost the original round: %+v", s)
					}
				}
				if mode == "running manual" {
					g.step()
					nextProbe(t, d)
				}
				if err := g.Act("cancel", "a"); err != nil {
					t.Fatal(err)
				}
				g.Observe("in-flight", "a", "different-failed-model", 502, "", "")
				g.Complete("in-flight")
				assertHeld := func(guard *Guard) {
					t.Helper()
					a := guard.View().Auths[0]
					if !a.Isolated || !a.Held || a.CancelledRecheck != round || a.Running || a.CanCancel ||
						a.Pending != "" || !a.Due.IsZero() || !a.NextProbe.IsZero() || !a.NextRecheck.IsZero() ||
						a.Trigger.Model != "fixture" {
						t.Fatalf("expected manual-only quarantine: %+v", a)
					}
				}
				assertHeld(g)
				if err := g.Act("cancel", "a"); !errors.Is(err, ErrNoQueuedProbe) {
					t.Fatalf("one click must cancel the round: %v", err)
				}
				finishProbe()
				g.wg.Wait()
				assertHeld(g)
				if len(g.View().History) != 0 || !g.View().Auths[0].LastCheck.Equal(last) {
					t.Fatal("a late match was applied after cancellation")
				}
				g.Close()

				reopened, err := Open(g.path, DefaultConfig(), h, d)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				reopened.now = func() time.Time { return *now }
				*now = now.Add(24 * time.Hour)
				reopened.step()
				assertHeld(reopened)
				if len(reopened.View().History) != 0 {
					t.Fatal("a cancelled recheck ran after restart")
				}
				updated := reopened.View()
				updated.Config.ExpectedModels = map[string]string{"fixture": "changed-reference"}
				if err := reopened.UpdateConfig(updated.Revision, updated.Config); err != nil {
					t.Fatal(err)
				}
				check := func(result Result) {
					t.Helper()
					d.result = result
					if err := reopened.Act("check", "a"); err != nil {
						t.Fatal(err)
					}
					reopened.step()
					if p := nextProbe(t, d); p.ID != "a" || p.Model != "fixture" || p.Expected != "fixture-reference" {
						t.Fatalf("manual check used a different target: %+v", p)
					}
					reopened.wg.Wait()
				}
				check(Result{Status: Transient, HTTPStatus: 503})
				*now = now.Add(24 * time.Hour)
				reopened.step()
				assertHeld(reopened)
				if len(reopened.View().History) != 1 {
					t.Fatal("manual failure rearmed automatic detection")
				}
				if mode == "queued" {
					if err := reopened.Act("check", "a"); err != nil {
						t.Fatal(err)
					}
					if err := reopened.Act("cancel", "a"); err != nil {
						t.Fatal(err)
					}
					assertHeld(reopened)
					if err := reopened.Act("release", "a"); err != nil {
						t.Fatal(err)
					}
				} else {
					check(Result{Status: Match})
				}
				if auth := reopened.View().Auths[0]; auth.Isolated || auth.Held || auth.CancelledRecheck != "" || auth.CancelledGatewayExpected != "" {
					t.Fatalf("release or verified match did not clear the manual hold: %+v", auth)
				}
			})
		}
	}
}

func TestManualRetryOfIdleOverrideKeepsIdleCancellation(t *testing.T) {
	g, _, d, now := setupGuard(t, Inconclusive)
	cfg := &g.state.Config
	cfg.ScanSeconds, cfg.IntervalSeconds = 1, 60
	off := false
	cfg.Auths["b"] = Override{Enabled: &off}
	s := g.state.Auths["a"]
	s.LastBusiness, s.WatchUntil = now.Add(-time.Hour), now.Add(-time.Hour)
	s.Pending, s.Due = "idle", now.Add(time.Second)
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	close(d.done)
	g.step()
	nextProbe(t, d)
	g.wg.Wait()
	if a := g.View().Auths[0]; a.Pending != "manual" || a.ManualFrom != "idle" || !a.Due.After(*now) {
		t.Fatalf("manual retry lost its origin: %+v", a)
	}

	*now = now.Add(10 * time.Second)
	for range 2 {
		if err := g.Act("check", "a"); err != nil {
			t.Fatal(err)
		}
	}
	if a := g.View().Auths[0]; a.ManualFrom != "idle" || !a.Due.Equal(*now) {
		t.Fatalf("repeated manual retry did not retain the original idle round: %+v", a)
	}
	if err := g.Act("cancel", "a"); err != nil {
		t.Fatal(err)
	}
	next := now.Add(time.Minute)
	*now = next.Add(-time.Second)
	g.step()
	if a := g.View().Auths[0]; a.Running || a.CanCancel || a.Pending != "" {
		t.Fatalf("idle detection ran early after cancellation: %+v", a)
	}
	*now = next
	g.step()
	if p := nextProbe(t, d); p.ID != "a" {
		t.Fatalf("next idle round tested the wrong target: %+v", p)
	}
	g.wg.Wait()
}

func TestNewBusinessErrorCanTriggerAfterCancellation(t *testing.T) {
	g, _, d, now := setupGuard(t, Match)
	g.state.Config.Default.Idle = false
	for _, id := range []string{"first", "second"} {
		if !g.Begin(id, "a") {
			t.Fatalf("%s was blocked after cancelling the previous round", id)
		}
		g.Observe(id, "a", "fixture", 503, "", "")
		if a := g.View().Auths[0]; a.Pending != "error" || !a.Isolated {
			t.Fatalf("business error was ignored: %+v", a)
		}
		g.Complete(id)
		if id == "first" {
			g.step()
			nextProbe(t, d)
			if err := g.Act("cancel", "a"); err != nil {
				t.Fatal(err)
			}
			g.wg.Wait()
			*now = now.Add(time.Second)
		}
	}
}

func TestManualActionExpeditesPendingManualRetry(t *testing.T) {
	g, _, d, _ := setupGuard(t, Inconclusive)
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	close(d.done)
	g.step()
	nextProbe(t, d)
	g.wg.Wait()
	if a := g.View().Auths[0]; a.Pending != "manual" || a.Retries != 1 {
		t.Fatalf("manual retry state = %+v", a)
	}
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	g.step()
	nextProbe(t, d)
	g.wg.Wait()
}

func TestExpeditedManualRetryWaitsForCooldownAndCapacity(t *testing.T) {
	g, h, d, now := setupGuard(t, Inconclusive)
	g.state.Config.Default.Idle = false
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	close(d.done)
	g.step()
	nextProbe(t, d)
	g.wg.Wait()
	originalDue := g.View().Auths[0].Due
	coolingUntil := now.Add(10 * time.Second)
	h.auths[0].CooldownUntil = coolingUntil
	g.nextInventory = time.Time{}
	if err := g.Act("check", "a"); err != nil {
		t.Fatal(err)
	}
	g.step()
	if a := g.View().Auths[0]; a.Running || !a.Due.Equal(*now) || !a.NextProbe.Equal(coolingUntil) {
		t.Fatalf("accelerated retry did not respect cooldown: %+v", a)
	}

	d.done = make(chan struct{})
	finishProbe := sync.OnceFunc(func() { close(d.done) })
	t.Cleanup(finishProbe)
	if err := g.Act("check", "b"); err != nil {
		t.Fatal(err)
	}
	g.step()
	if b := nextProbe(t, d); b.ID != "b" {
		t.Fatalf("cooling retry took the concurrency slot: %+v", b)
	}
	*now = coolingUntil
	g.step()
	if a := g.View().Auths[0]; a.Running || a.Pending != "manual" {
		t.Fatalf("retry did not wait for the provider slot: %+v", a)
	}
	finishProbe()
	g.wg.Wait()
	g.step()
	if a := nextProbe(t, d); a.ID != "a" || !now.Before(originalDue) {
		t.Fatalf("retry did not start ahead of its original due time: %+v", a)
	}
	g.wg.Wait()
}
