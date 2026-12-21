package fingerprint

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	lmfpd "github.com/Ikaleio/dubias/sdk/go"
	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/guard"
)

func TestClassificationRequiresValidCalibratedRound(t *testing.T) {
	p := .9
	a := lmfpd.Analysis{
		Decision: "scored", UsedOutputs: 3, Prediction: "reference",
		Probability: &p, ProbabilityStatus: "reference_calibrated",
		Evidence: lmfpd.Evidence{Insufficient: true},
	}
	if got := classify(&a, "expected", .9); got.Status != guard.Mismatch || got.Reason != "" {
		t.Fatalf("classification = %+v", got)
	}
	if got := classify(&a, "reference", .9); got.Status != guard.Match || got.Reason != "" {
		t.Fatalf("classification = %+v", got)
	}
	for _, tc := range []struct {
		name   string
		change func(*lmfpd.Analysis)
	}{
		{"incomplete round", func(a *lmfpd.Analysis) { a.UsedOutputs = 2 }},
		{"unscorable reply", func(a *lmfpd.Analysis) { a.Decision = "not_model" }},
		{"missing prediction", func(a *lmfpd.Analysis) { a.Prediction = "" }},
		{"uncalibrated score", func(a *lmfpd.Analysis) { a.ProbabilityStatus = "unavailable" }},
		{"missing probability", func(a *lmfpd.Analysis) { a.Probability = nil }},
		{"below threshold", func(a *lmfpd.Analysis) { v := math.Nextafter(.9, 0); a.Probability = &v }},
		{"out of range", func(a *lmfpd.Analysis) { v := 1.01; a.Probability = &v }},
		{"invalid probability", func(a *lmfpd.Analysis) { v := math.NaN(); a.Probability = &v }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			analysis := a
			tc.change(&analysis)
			if got := classify(&analysis, "expected", .9); got.Status != guard.Inconclusive || got.Reason != "insufficient_evidence" {
				t.Fatalf("classification = %+v", got)
			}
		})
	}
}

func TestSolUsesSharedClassOnlyWhenPresent(t *testing.T) {
	probability := .92
	analysis := lmfpd.Analysis{
		Decision: "scored", UsedOutputs: 3, Prediction: astraModel,
		Probability: &probability, ProbabilityStatus: "reference_calibrated",
	}
	combined := reference{sharedAstraSol: true}
	expected := combined.expectedModel(guard.ModelGPT61Sol)
	if expected != astraModel {
		t.Fatalf("combined reference = %q", expected)
	}
	if got := combined.classify(&analysis, expected, .9); got.Status != guard.Match ||
		got.Detected != astraModel || got.DetectedClass != "gpt-6-astra / gpt-6.1-sol" {
		t.Fatalf("shared classification = %+v", got)
	}
	if got := combined.classify(&analysis, expected, .95); got.Status != guard.Inconclusive {
		t.Fatalf("shared class bypassed the probability threshold: %+v", got)
	}
	analysis.Prediction = "other"
	if got := combined.classify(&analysis, expected, .9); got.Status != guard.Mismatch || got.DetectedClass != "" {
		t.Fatalf("unrelated classification = %+v", got)
	}
	separate := reference{}
	analysis.Prediction = astraModel
	if got := separate.classify(&analysis, separate.expectedModel(guard.ModelGPT61Sol), .9); got.Status != guard.Mismatch || got.DetectedClass != "" {
		t.Fatalf("separate reference applied the combined class: %+v", got)
	}
}

func TestJSONSampleValidation(t *testing.T) {
	for _, tc := range []struct {
		protocol, body, text string
		status               guard.Status
	}{
		{"openai", `{"choices":[{"finish_reason":"stop","message":{"content":"1,2"}}]}`, "1,2", ""},
		{"openai", `{"choices":[{"finish_reason":"length","message":{"content":"1,2"}}]}`, "1,2", guard.Inconclusive},
		{"claude", `{"stop_reason":"end_turn","content":[{"type":"text","text":"1,2"}]}`, "1,2", ""},
		{"openai-response", `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"1,2"}]}]}`, "1,2", ""},
		{"openai-response", `{"error":{"code":"server_is_overloaded"}}`, "", guard.Transient},
	} {
		if text, status := decodeSample(tc.protocol, []byte(tc.body)); text != tc.text || status != tc.status {
			t.Errorf("%s: got %q, %q", tc.protocol, text, status)
		}
	}
}

type sampleFunc func(context.Context, guard.Probe, []byte, string) (Response, error)

func (f sampleFunc) Sample(ctx context.Context, p guard.Probe, body []byte, beta string) (Response, error) {
	return f(ctx, p, body, beta)
}

func TestPinnedProbeWithRealReference(t *testing.T) {
	dir := os.Getenv("MFG_TEST_REFERENCE")
	if dir == "" {
		t.Skip("set MFG_TEST_REFERENCE to the pinned lm-detector data directory")
	}
	seen := map[string]bool{}
	probe := guard.Probe{Auth: guard.Auth{ID: "a", Provider: "codex", ProbeFormat: "openai-response"}, Model: "alias", Timeout: time.Second, Probability: .9}
	d, err := Open(t.Context(), dir, sampleFunc(func(_ context.Context, p guard.Probe, body []byte, beta string) (Response, error) {
		var request map[string]any
		if err := json.Unmarshal(body, &request); err != nil {
			t.Fatal(err)
		}
		if p.ID != "a" || p.Model != probe.Model || p.Protocol() != "openai-response" || beta != "" || request["model"] != probe.Model || seen[string(body)] {
			t.Fatalf("unlocked or duplicate probe: %+v", p)
		}
		seen[string(body)] = true
		return Response{Status: 200, Body: []byte(`{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"1,2"}]}]}`)}, nil
	}))
	if err != nil || len(d.Models()) == 0 {
		t.Fatalf("load reference: %v", err)
	}
	for _, target := range [][2]string{{"alias", d.Models()[0]}, {guard.ModelGPT61Sol, guard.ModelGPT61Sol}} {
		probe.Model, probe.Expected = target[0], target[1]
		clear(seen)
		if got := d.Check(t.Context(), probe); len(seen) != 3 || got.Status != guard.Inconclusive || len(got.Samples) != 3 || got.Samples[0].Prompt == "" || got.Samples[0].Reply != "1,2" || got.Samples[0].Accepted {
			t.Fatalf("%s: samples = %d, result = %+v", probe.Model, len(seen), got)
		}
	}
}

func TestSDKSamplingOptionsInRequest(t *testing.T) {
	for _, tc := range []struct {
		api, effort, tier, wantBody, wantBeta string
	}{
		{"responses", "xhigh", "fast", `{"input":[{"content":"sample","role":"user"}],"model":"fixture","reasoning":{"effort":"xhigh"},"service_tier":"fast","store":false,"stream":false}`, ""},
		{"chat_completions", "low", "flex", `{"messages":[{"content":"sample","role":"user"}],"model":"fixture","reasoning_effort":"low","service_tier":"flex","stream":false}`, ""},
		{"messages", "none", "fast", `{"max_tokens":8192,"messages":[{"content":"sample","role":"user"}],"model":"fixture","speed":"fast","stream":false,"thinking":{"type":"disabled"}}`, "fast-mode-2026-02-01"},
	} {
		t.Run(tc.api, func(t *testing.T) {
			p := guard.Probe{Model: "fixture", Timeout: time.Second, SamplingOptions: guard.SamplingOptions{
				API: tc.api, ReasoningEffort: tc.effort, ServiceTier: tc.tier,
			}}
			opts := lmfpd.DetectConfig{BaseURL: "https://unused.invalid", APIKey: "unused", Model: p.Model,
				API: protocolAPI(p.Protocol()), Effort: p.ReasoningEffort, ServiceTier: p.ServiceTier, NoStream: true}
			sampler := sampleFunc(func(_ context.Context, _ guard.Probe, body []byte, beta string) (Response, error) {
				if string(body) != tc.wantBody || beta != tc.wantBeta {
					t.Fatalf("body = %s, beta = %q", body, beta)
				}
				return Response{Status: 200}, nil
			})
			sampleChallenge(t.Context(), p, sampler, opts, lmfpd.Challenge{Prompt: "sample", ExpectedCount: 1})
		})
	}
}

func TestPartialRankingAndAuditReplies(t *testing.T) {
	dir := os.Getenv("MFG_TEST_REFERENCE")
	if dir == "" {
		t.Skip("set MFG_TEST_REFERENCE to the pinned lm-detector data directory")
	}
	numbers := make([]string, 300)
	for i := range numbers {
		// Alternate between two non-overlapping ranges.
		numbers[i] = strconv.Itoa(1 + i*7%150 + (i%2)*200)
	}
	const secret = "authorization: Bearer fixture-sensitive-token"
	longReply := strings.Join(numbers, ", ")
	var calls int
	probe := guard.Probe{Auth: guard.Auth{ProbeFormat: "openai"}, Model: "fixture", Probability: 1, Timeout: time.Second}
	d, err := Open(t.Context(), dir, sampleFunc(func(_ context.Context, _ guard.Probe, _ []byte, _ string) (Response, error) {
		calls++
		text := secret + "\n" + longReply
		if calls == 2 {
			text = secret
		}
		body := `{"choices":[{"finish_reason":"stop","message":{"content":` + strconv.Quote(text) + `}}]}`
		return Response{Status: 200, Body: []byte(body)}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// A readable bank alone does not prove that the SDK can calibrate it.
	output := lmfpd.Output{Text: longReply, ExpectedCount: len(numbers)}
	full, err := d.active.Load().engine.Analyze([]lmfpd.Output{output, output, output}, true)
	if err != nil || full.Decision != "scored" || full.ProbabilityStatus != "reference_calibrated" ||
		full.Probability == nil || full.UsedOutputs != 3 || full.Prediction == "" {
		t.Fatalf("SDK cannot calibrate the pinned reference: %v, %v", full, err)
	}
	probe.Expected = d.Models()[0]
	got := d.Check(t.Context(), probe)
	if got.Status != guard.Inconclusive || got.Detected == "" || got.Probability != nil || len(got.Samples) != 3 {
		t.Fatalf("partial result = %+v", got)
	}
	for i, sample := range got.Samples {
		if !sample.ReplyRedacted || strings.Contains(sample.Reply, secret) || sample.Accepted != (i != 1) ||
			(sample.Reply != "") != (i != 1) {
			t.Fatalf("audit sample %d is invalid: %+v", i, sample)
		}
	}
}
