package guard

import (
	"errors"
	"testing"
	"time"
)

func TestCancelQueuedAndRunningProbes(t *testing.T) {
	g, _, d, _ := setupGuard(t, Match)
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
	close(d.done)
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
	}{
		{name: "legacy mismatch", reason: mismatchRecheck},
		{name: "legacy gateway", reason: gatewayRecheck},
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
			switch tc.reason {
			case mismatchRecheck:
				s.LegacyRecheckSkippedAt = *now
			case gatewayRecheck:
				s.LegacyGatewaySkippedAt = *now
			}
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

func TestSkipAutomaticRoundFromCancellationTime(t *testing.T) {
	for _, round := range []string{"idle", mismatchRecheck, gatewayRecheck} {
		for _, mode := range []string{"automatic", "manual override", "running override"} {
			t.Run(round+"/"+mode, func(t *testing.T) {
				g, h, d, now := setupGuard(t, Match)
				*now = time.Now().UTC()
				cfg := &g.state.Config
				cfg.ScanSeconds, cfg.IntervalSeconds, cfg.MismatchRecheckSeconds, cfg.GatewayRecheckSeconds = 1, 60, 120, 180
				off := false
				cfg.Auths = map[string]Override{"b": {Enabled: &off}}
				s := g.state.Auths["a"]
				last := now.Add(-time.Hour)
				s.LastBusiness, s.LastCheck, s.WatchUntil = last, last, last
				s.Pending, s.Due = round, *now
				interval := time.Minute
				if round != "idle" {
					s.Isolated, s.Held = true, true
					s.Trigger = Trigger{Reason: "http_status", Model: "fixture", At: last}
					if round == mismatchRecheck {
						s.Abnormal = &Abnormal{Confirmed: last, Expected: "fixture-reference", RequestModel: "fixture"}
						interval = 2 * time.Minute
					} else {
						interval = 3 * time.Minute
					}
				}
				if mode == "running override" {
					g.step()
					nextProbe(t, d)
				}
				if mode != "automatic" {
					if err := g.Act("check", "a"); err != nil {
						t.Fatal(err)
					}
				}
				if err := g.Act("cancel", "a"); err != nil {
					t.Fatal(err)
				}
				if err := g.Act("cancel", "a"); !errors.Is(err, ErrNoQueuedProbe) {
					t.Fatalf("second click cancelled another round: %v", err)
				}
				g.Close()
				reopened, err := Open(g.path, DefaultConfig(), h, d)
				if err != nil {
					t.Fatal(err)
				}
				defer reopened.Close()
				reopened.now = func() time.Time { return *now }
				next := now.Add(interval)
				*now = next.Add(-time.Second)
				reopened.step()
				view := reopened.View()
				a := view.Auths[0]
				if a.Running || a.CanCancel || a.Isolated != (round != "idle") || !a.LastCheck.Equal(last) || len(view.History) != 0 {
					t.Fatalf("wrong state just before next interval: %+v", a)
				}
				close(d.done)
				*now = next
				reopened.step()
				if p := nextProbe(t, d); p.Model != "fixture" || p.Expected != "fixture-reference" || p.ID != "a" {
					t.Fatalf("automatic check changed target: %+v", p)
				}
				reopened.wg.Wait()
			})
		}
	}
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

func TestNewInFlightBusinessErrorPreemptsRescheduledGatewayRecheck(t *testing.T) {
	g, _, _, now := setupGuard(t, Match)
	if !g.Begin("in-flight", "a") {
		t.Fatal("failed to start business request")
	}
	s := g.state.Auths["a"]
	s.Isolated, s.Held = true, true
	s.Trigger = Trigger{Reason: "http_status", Model: "fixture", At: now.Add(-time.Minute)}
	s.Pending, s.Due = gatewayRecheck, now.Add(time.Minute)
	if err := g.Act("cancel", "a"); err != nil {
		t.Fatal(err)
	}
	g.Observe("in-flight", "a", "fixture", 502, "", "")
	if a := g.View().Auths[0]; a.Pending != "error" || a.Trigger.Status != 502 || !a.Isolated {
		t.Fatalf("business error did not preempt the scheduled check: %+v", a)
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
