package main

import (
	"slices"
	"testing"
	"time"

	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/guard"
)

func TestQueryViewFiltersBeforePagingAndKeepsGlobalTotals(t *testing.T) {
	auths := []guard.AuthView{
		{Auth: guard.Auth{ID: "a", Name: "a.json", Provider: "kimi", Cooling: true}},
		{Auth: guard.Auth{ID: "b", Name: "b.json", Provider: "codex"}, AuthState: guard.AuthState{Isolated: true}},
		{Auth: guard.Auth{ID: "c", Name: "c.json", Provider: "codex"}},
	}
	history := make([]guard.Record, 0, 22)
	now := time.Now()
	for i := range 21 {
		r := guard.Record{At: now.Add(-time.Duration(i) * time.Second), AuthID: "b", Result: guard.Result{Status: guard.Match}, Action: "matched"}
		if i == 20 {
			r.Result.Status = guard.Transient
			r.Action = "retry_scheduled"
		}
		history = append(history, r)
	}
	history = append(history, guard.Record{At: now.Add(-time.Minute), AuthID: "c"})
	view := managementView{View: guard.View{Auths: auths, History: history}}
	view.paginate(viewQuery{
		Auth:             pageRequest{Page: 80, Size: 1, Status: "cooling", Provider: "codex"},
		History:          pageRequest{Size: 1, Search: "等待重试", Status: "transient"},
		NativeCoolingIDs: &[]string{"b"}, SelectedIDs: []string{"missing", "a", "b"},
	})

	if len(view.Auths) != 1 || view.Auths[0].ID != "b" || !view.Auths[0].Cooling ||
		view.AuthPage.Page != 1 || view.AuthPage.Total != 3 || view.Overview.Cooling != 1 || view.Overview.Normal != 2 {
		t.Fatalf("auth page or overview: %+v / %+v", view.AuthPage, view.Overview)
	}
	if !slices.Equal(view.Providers, []string{"codex", "kimi"}) || !slices.Equal(view.ValidSelected, []string{"a", "b"}) {
		t.Fatalf("providers = %v, selection = %v", view.Providers, view.ValidSelected)
	}
	if len(view.History) != 1 || view.History[0].Action != "retry_scheduled" || view.HistoryPage.Total != 22 {
		t.Fatalf("history page = %+v / %v", view.HistoryPage, view.History)
	}
	summary := view.Detections["b"]
	if summary.Match != 20 || summary.Mismatch != 0 || summary.Failed != 1 || len(summary.Recent) != 16 || !summary.Recent[0].At.Equal(now) {
		t.Fatalf("summary = %+v", summary)
	}
}
