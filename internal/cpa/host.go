// Package cpa adapts the native CLIProxyAPI RPC contract to the guard.
package cpa

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/fingerprint"
	"github.com/Sh4peshifting/cpa-model-fingerprint-guard/internal/guard"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type Call func(context.Context, string, any, any) error

type Host struct {
	call   Call
	native atomic.Bool
	marker string
}

const (
	probeHeader    = "X-Model-Fingerprint-Guard-Probe"
	internalSource = "plugin_host_model_callback"
)

func NewHost(call Call, native bool) (*Host, error) {
	var token [32]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	h := &Host{call: call, marker: hex.EncodeToString(token[:])}
	h.SetNativeDiagnostics(native)
	return h, nil
}

func (h *Host) SetNativeDiagnostics(enabled bool) { h.native.Store(enabled) }

func (h *Host) List(ctx context.Context) ([]guard.Auth, error) {
	var result struct {
		Files []pluginapi.HostAuthFileEntry `json:"files"`
	}
	if err := h.call(ctx, pluginabi.MethodHostAuthList, struct{}{}, &result); err != nil {
		return nil, err
	}
	auths := make([]guard.Auth, 0, len(result.Files))
	for _, a := range result.Files {
		if isPhysicalAuth(a) {
			auths = append(auths, h.auth(a))
		}
	}
	return auths, nil
}

func isPhysicalAuth(a pluginapi.HostAuthFileEntry) bool {
	return a.ID != "" && !a.RuntimeOnly && a.Source == "file" && a.Path != ""
}

func (h *Host) LookupAuth(ctx context.Context, id, index string) (guard.Auth, error) {
	var result pluginapi.HostAuthGetRuntimeResponse
	if err := h.call(ctx, pluginabi.MethodHostAuthGetRuntime, pluginapi.HostAuthGetRequest{AuthIndex: index}, &result); err != nil {
		return guard.Auth{}, err
	}
	if result.Auth.ID != id || !isPhysicalAuth(result.Auth) {
		return guard.Auth{}, guard.ErrUnknownAuth
	}
	return h.auth(result.Auth), nil
}

func (h *Host) auth(a pluginapi.HostAuthFileEntry) guard.Auth {
	format := nativeFormat(a.Provider, a.AccountType)
	// Only keep values required by scheduling. In particular, discard Account,
	// Note, Email, BaseURL and any raw status messages from the host.
	snapshot := fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d\x00%d\x00%d",
		a.AuthIndex, a.Path, a.Provider, a.Size, a.ModTime.UnixNano(), a.CreatedAt.UnixNano(), a.LastRefresh.UnixNano())
	digest := sha256.Sum256([]byte(snapshot))
	var deadline time.Time
	if a.Unavailable && a.NextRetryAfter.After(time.Now()) {
		deadline = a.NextRetryAfter.UTC()
	}
	return guard.Auth{
		ID: a.ID, Name: a.Name, Provider: strings.ToLower(a.Provider),
		Disabled: a.Disabled || a.Status == "disabled",
		Cooling:  !deadline.IsZero(), CooldownUntil: deadline,
		Probeable: h.native.Load() && format != "", ProbeFormat: format, Version: hex.EncodeToString(digest[:]),
	}
}

func nativeFormat(provider, kind string) string {
	if kind != "oauth" {
		return ""
	}
	switch strings.ToLower(provider) {
	case "codex":
		return "openai-response"
	case "claude":
		return "claude"
	case "gemini-cli", "kimi", "kimi-ai":
		return "openai"
	default:
		return ""
	}
}

func (h *Host) Sample(ctx context.Context, p guard.Probe, body []byte, anthropicBeta string) (fingerprint.Response, error) {
	if !h.native.Load() || p.ID == "" || p.Model == "" || p.ProbeFormat == "" {
		return fingerprint.Response{}, guard.ErrUnavailable
	}
	auths, err := h.List(ctx)
	if err != nil {
		return fingerprint.Response{}, err
	}
	var valid bool
	for _, a := range auths {
		if a.ID == p.ID && a.Version == p.Version && a.Provider == p.Provider && a.ProbeFormat == p.ProbeFormat && !a.Disabled && a.Probeable {
			if a.CooldownUntil.After(time.Now()) {
				return fingerprint.Response{CooldownUntil: a.CooldownUntil}, guard.ErrUnavailable
			}
			valid = true
			break
		}
	}
	if !valid {
		return fingerprint.Response{}, guard.ErrUnavailable
	}
	protocol := p.Protocol()
	headers := http.Header{probeHeader: []string{h.marker}}
	if protocol == "claude" && anthropicBeta != "" {
		headers.Set("Anthropic-Beta", anthropicBeta)
	}
	req := pluginapi.HostModelExecutionRequest{
		EntryProtocol: protocol, ExitProtocol: protocol, Model: p.Model,
		Body: body, Headers: headers,
		ForcedProvider: p.Provider, AuthID: p.ID,
	}
	var result pluginapi.HostModelExecutionResponse
	if err := h.call(ctx, pluginabi.MethodHostModelExecute, req, &result); err != nil {
		var rpcErr *pluginabi.Error
		if errors.As(err, &rpcErr) {
			// The body is only inspected for overload. The detector never stores it.
			return fingerprint.Response{
				Status: rpcErr.HTTPStatus, Body: []byte(rpcErr.Message),
				CooldownUntil: modelCooldownUntil(rpcErr, p.Model, time.Now().UTC()),
			}, err
		}
		return fingerprint.Response{}, err
	}
	return fingerprint.Response{Status: result.StatusCode, Body: result.Body}, nil
}

func modelCooldownUntil(err *pluginabi.Error, model string, now time.Time) time.Time {
	// Native model cooldown is carried in the pinned execution's structured
	// error. An upstream Retry-After alone does not establish a CPA cooldown.
	if err.HTTPStatus != http.StatusTooManyRequests || len(err.Message) > 16<<10 {
		return time.Time{}
	}
	var payload struct {
		Error struct {
			Code         string `json:"code"`
			Model        string `json:"model"`
			ResetSeconds int64  `json:"reset_seconds"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(err.Message), &payload) != nil || payload.Error.Code != "model_cooldown" || payload.Error.Model != model {
		return time.Time{}
	}
	seconds := payload.Error.ResetSeconds
	if seconds <= 0 || seconds > math.MaxInt64/int64(time.Second) {
		return time.Time{}
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

func (h *Host) ownProbe(meta map[string]any, headers http.Header) bool {
	return stringMeta(meta, "source") == internalSource && stringMeta(meta, "pinned_auth_id") != "" &&
		headers.Get(probeHeader) == h.marker
}

func stringMeta(meta map[string]any, key string) string {
	v, _ := meta[key].(string)
	return v
}
