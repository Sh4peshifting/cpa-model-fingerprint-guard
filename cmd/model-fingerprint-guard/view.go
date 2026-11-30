package main

import (
	"slices"
	"strings"
	"time"

	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/fingerprint"
	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/guard"
)

const maxBatchSize = 250

type pageRequest struct {
	Page     int    `json:"page"`
	Size     int    `json:"page_size"`
	Search   string `json:"search"`
	Status   string `json:"status"`
	Provider string `json:"provider,omitempty"`
}

type viewQuery struct {
	Auth             pageRequest `json:"auth"`
	History          pageRequest `json:"history"`
	NativeCoolingIDs *[]string   `json:"native_cooling_ids"`
	SelectedIDs      []string    `json:"selected_ids"`
}

func (q viewQuery) valid() bool {
	for _, p := range []pageRequest{q.Auth, q.History} {
		if p.Page < 0 || p.Size < 0 || p.Size > 100 || len(p.Search) > 1024 {
			return false
		}
	}
	return len(q.SelectedIDs) <= maxBatchSize &&
		slices.Contains([]string{"", "normal", "disabled", "isolated", "cooling", "pending"}, q.Auth.Status) &&
		slices.Contains([]string{"", "match", "mismatch", "transient", "inconclusive", "unsupported", "cancelled"}, q.History.Status)
}

type pageInfo struct {
	Page        int      `json:"page"`
	Size        int      `json:"page_size"`
	Pages       int      `json:"pages"`
	Total       int      `json:"total"`
	Filtered    int      `json:"filtered"`
	MatchingIDs []string `json:"matching_ids,omitempty"`
}

func page[T any](items []T, p pageRequest, total int) ([]T, pageInfo) {
	size := p.Size
	if size == 0 {
		size = 20
	}
	pages := max(1, (len(items)+size-1)/size)
	number := min(max(1, p.Page), pages)
	start := (number - 1) * size
	return items[start:min(start+size, len(items))], pageInfo{
		Page: number, Size: size, Pages: pages, Total: total, Filtered: len(items),
	}
}

type overview struct {
	Total    int              `json:"total"`
	Enabled  int              `json:"enabled"`
	Normal   int              `json:"normal"`
	Isolated int              `json:"isolated"`
	Running  int              `json:"running"`
	Pending  int              `json:"pending"`
	Cooling  int              `json:"cooling"`
	Manual   int              `json:"manual"`
	Recent   []guard.AuthView `json:"recent"`
}

type detection struct {
	At     time.Time    `json:"at"`
	Status guard.Status `json:"status"`
}

type detectionSummary struct {
	Match    int         `json:"match"`
	Mismatch int         `json:"mismatch"`
	Failed   int         `json:"failed"`
	Recent   []detection `json:"recent"`
}

type managementView struct {
	guard.View
	Reference     fingerprint.ReferenceInfo   `json:"reference"`
	Runtime       runtimeSettings             `json:"runtime_settings"`
	AuthPage      *pageInfo                   `json:"auth_page,omitempty"`
	HistoryPage   *pageInfo                   `json:"history_page,omitempty"`
	Overview      *overview                   `json:"overview,omitempty"`
	Providers     []string                    `json:"providers,omitempty"`
	Detections    map[string]detectionSummary `json:"detections,omitempty"`
	ValidSelected []string                    `json:"valid_selected_ids,omitempty"`
}

func (v *managementView) paginate(q viewQuery) {
	q.Auth.Search = strings.ToLower(strings.TrimSpace(q.Auth.Search))
	q.History.Search = strings.ToLower(strings.TrimSpace(q.History.Search))
	cooling := make(map[string]bool)
	if q.NativeCoolingIDs != nil {
		for _, id := range *q.NativeCoolingIDs {
			cooling[id] = true
		}
	}
	providers := make(map[string]bool)
	selected := make(map[string]bool, len(q.SelectedIDs))
	for _, id := range q.SelectedIDs {
		selected[id] = true
	}
	v.ValidSelected = []string{}
	summary := overview{Recent: []guard.AuthView{}, Total: len(v.Auths)}
	matching := make([]guard.AuthView, 0, len(v.Auths))
	for _, auth := range v.Auths {
		if selected[auth.ID] {
			v.ValidSelected = append(v.ValidSelected, auth.ID)
		}
		if q.NativeCoolingIDs != nil {
			auth.Cooling = cooling[auth.ID]
		}
		providers[auth.Provider] = true
		summary.add(auth)
		if matchesAuth(auth, q.Auth) {
			matching = append(matching, auth)
		}
	}
	slices.SortStableFunc(summary.Recent, func(a, b guard.AuthView) int { return b.Trigger.At.Compare(a.Trigger.At) })
	summary.Recent = summary.Recent[:min(6, len(summary.Recent))]
	v.Overview = &summary
	for provider := range providers {
		if provider != "" {
			v.Providers = append(v.Providers, provider)
		}
	}
	slices.Sort(v.Providers)
	auths, authPage := page(matching, q.Auth, len(v.Auths))
	if len(matching) <= maxBatchSize {
		for _, a := range matching {
			authPage.MatchingIDs = append(authPage.MatchingIDs, a.ID)
		}
	}
	v.Auths, v.AuthPage = auths, &authPage

	v.Detections = make(map[string]detectionSummary, len(auths))
	for _, a := range auths {
		v.Detections[a.ID] = detectionSummary{}
	}
	history := make([]guard.Record, 0, len(v.History))
	for _, record := range v.History {
		if s, ok := v.Detections[record.AuthID]; ok {
			switch record.Result.Status {
			case guard.Match:
				s.Match++
			case guard.Mismatch:
				s.Mismatch++
			default:
				s.Failed++
			}
			if len(s.Recent) < 16 {
				s.Recent = append(s.Recent, detection{At: record.At, Status: record.Result.Status})
			}
			v.Detections[record.AuthID] = s
		}
		if matchesHistory(record, q.History) {
			history = append(history, record)
		}
	}
	records, historyPage := page(history, q.History, len(v.History))
	v.History, v.HistoryPage = records, &historyPage
}

func matchesAuth(a guard.AuthView, p pageRequest) bool {
	if p.Provider != "" && !strings.EqualFold(a.Provider, p.Provider) {
		return false
	}
	switch p.Status {
	case "normal":
		if a.Disabled || a.Isolated || a.Cooling {
			return false
		}
	case "disabled":
		if !a.Disabled {
			return false
		}
	case "isolated":
		if !a.Isolated || a.Disabled {
			return false
		}
	case "cooling":
		if !a.Cooling {
			return false
		}
	case "pending":
		if a.Pending == "" || a.Running {
			return false
		}
	}
	if p.Search == "" {
		return true
	}
	models := []string{a.Name, a.ID, a.Policy.Model, a.Policy.Expect, a.LastModel, a.LastExpected, a.LastResult.Detected, a.LastResult.DetectedClass}
	return strings.Contains(strings.ToLower(strings.Join(models, " ")), p.Search)
}

func matchesHistory(r guard.Record, p pageRequest) bool {
	if p.Status != "" && string(r.Result.Status) != p.Status {
		return false
	}
	if p.Search == "" {
		return true
	}
	values := []string{r.Name, r.AuthID, r.Model, r.Expect, r.Result.Detected, r.Result.DetectedClass, r.Action, historyActionLabel[r.Action]}
	return strings.Contains(strings.ToLower(strings.Join(values, " ")), p.Search)
}

var historyActionLabel = map[string]string{
	"matched": "一致，解除插件隔离", "recorded": "已记录", "confirm_again": "等待复核",
	"different_model": "测试模型与异常模型不同，等待人工", "confirmed_isolation": "已确认不一致，保持隔离",
	"held_by_policy": "保持隔离", "host_mutation_unavailable": "保持隔离", "host_write_failed": "保持隔离",
	"persistence_failed": "状态写入失败", "held_unsupported": "不支持检测，等待人工",
	"retries_exhausted": "重试耗尽", "retry_scheduled": "等待重试", "cooldown_wait": "等待宿主冷却结束",
	"gateway_recheck_scheduled": "保持隔离，等待恢复复检", "recheck_kept_isolated": "复检未通过，保持隔离",
}

func (o *overview) add(a guard.AuthView) {
	if a.Policy.Enabled {
		o.Enabled++
	}
	if !a.Disabled && !a.Isolated && !a.Cooling {
		o.Normal++
	}
	if a.Isolated && !a.Disabled {
		o.Isolated++
	}
	if a.Running {
		o.Running++
	}
	if a.Pending != "" && !a.Running {
		o.Pending++
	}
	if a.Cooling {
		o.Cooling++
	}
	if a.Held && !a.Disabled && a.Pending == "" && a.NextRecheck.IsZero() && a.NextProbe.IsZero() {
		o.Manual++
	}
	if !a.Trigger.At.IsZero() {
		o.Recent = append(o.Recent, a)
	}
}
