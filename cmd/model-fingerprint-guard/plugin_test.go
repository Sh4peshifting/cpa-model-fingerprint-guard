package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
)

func TestLifecycleSchemaOffer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		offer string
		err   string
	}{
		{name: "schema 10", offer: `"schema_version":10,`},
		{name: "schema 11", offer: `"schema_version":11,`},
		{name: "higher schema", offer: `"schema_version":100,`},
		{name: "older schema", offer: `"schema_version":9,`, err: "requires schema 10 or later"},
		{name: "missing", err: "schema_version is required"},
		{name: "null", offer: `"schema_version":null,`, err: "schema_version is required"},
		{name: "zero", offer: `"schema_version":0,`, err: "must be a positive integer"},
		{name: "negative", offer: `"schema_version":-1,`, err: "schema_version"},
		{name: "fractional", offer: `"schema_version":10.5,`, err: "schema_version"},
		{name: "quoted", offer: `"schema_version":"11",`, err: "schema_version"},
		{name: "overflow", offer: `"schema_version":4294967296,`, err: "schema_version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte("{" + tc.offer + `"config_yaml":"e30=","multi_auth_providers":true}`)
			config, err := decodeLifecycleRequest(input)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("decode error = %v, want %q", err, tc.err)
				}
				for _, method := range []string{pluginabi.MethodPluginRegister, pluginabi.MethodPluginReconfigure} {
					if response, err := dispatch(method, input, nil); response != nil || err == nil || !strings.Contains(err.Error(), tc.err) {
						t.Fatalf("%s response = %v, error = %v", method, response, err)
					}
				}
				return
			}
			if err != nil || string(config) != "{}" {
				t.Fatalf("config = %q, error = %v", config, err)
			}

			data, err := json.Marshal(registration())
			if err != nil {
				t.Fatal(err)
			}
			var response struct {
				Schema       uint32          `json:"schema_version"`
				Capabilities map[string]bool `json:"capabilities"`
			}
			if err := json.Unmarshal(data, &response); err != nil {
				t.Fatal(err)
			}
			if response.Schema != 10 {
				t.Fatalf("advertised schema = %d, want 10", response.Schema)
			}
			want := map[string]bool{
				"scheduler": true, "scheduler_across_priorities": true,
				"request_interceptor": true, "request_interceptor_omit_body_before": true,
				"request_interceptor_omit_body_after": true, "request_lifecycle_plugin": true,
				"usage_plugin": true, "response_stream_interceptor": true, "management_api": true,
			}
			if !reflect.DeepEqual(response.Capabilities, want) {
				t.Fatalf("advertised capabilities = %v, want %v", response.Capabilities, want)
			}
		})
	}
}

func TestRegisterAndReconfigureKeepSchema10(t *testing.T) {
	reference := os.Getenv("MFG_TEST_REFERENCE")
	if reference == "" {
		t.Skip("MFG_TEST_REFERENCE is needed to instantiate the plugin")
	}
	t.Setenv("MODEL_FINGERPRINT_GUARD_STATE_DIR", t.TempDir())
	t.Cleanup(stopPlugin)
	hostCall := func(_ context.Context, _ string, _, _ any) error { return nil }

	for _, step := range []struct {
		method string
		offer  uint32
		native bool
	}{
		{pluginabi.MethodPluginRegister, 11, false},
		{pluginabi.MethodPluginReconfigure, 100, true},
	} {
		config := []byte(fmt.Sprintf("reference-dir: %q\nnative-diagnostics: %t\n", reference, step.native))
		input, err := json.Marshal(map[string]any{"schema_version": step.offer, "config_yaml": config})
		if err != nil {
			t.Fatal(err)
		}
		result, err := dispatch(step.method, input, hostCall)
		if err != nil {
			t.Fatalf("%s: %v", step.method, err)
		}
		if got := result.(map[string]any)["schema_version"]; got != uint32(10) {
			t.Fatalf("%s schema = %v, want 10", step.method, got)
		}
		if p := instance.Load(); p == nil || p.options.Native != step.native {
			t.Fatalf("%s did not apply the configuration", step.method)
		}
	}
}
