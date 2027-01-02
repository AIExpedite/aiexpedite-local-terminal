// A computer without a graphics card says so (gatherGPU, systemInfoExtended.go).
package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGatherGPUTellsNoCardFromNotKnown(t *testing.T) {
	type answer struct {
		out string
		ok  bool
	}
	failed := answer{}
	none := []gpuInfo{}
	cases := []struct {
		name    string
		gather  func() []gpuInfo
		answers map[string]answer
		want    []gpuInfo
	}{
		{"macOS, no card", gatherGPUDarwin, map[string]answer{"system_profiler": {`{"SPDisplaysDataType":[]}`, true}}, none},
		{"macOS, the probe failed", gatherGPUDarwin, map[string]answer{"system_profiler": failed}, nil},
		{"macOS, another answer", gatherGPUDarwin, map[string]answer{"system_profiler": {`{}`, true}}, nil},
		{"macOS, a card without a name", gatherGPUDarwin, map[string]answer{"system_profiler": {`{"SPDisplaysDataType":[{}]}`, true}}, nil},
		{"macOS, a card", gatherGPUDarwin, map[string]answer{"system_profiler": {`{"SPDisplaysDataType":[{"sppci_model":"Apple M3","spdisplays_vendor":"sppci_vendor_apple"}]}`, true}},
			[]gpuInfo{{Name: "Apple M3", Vendor: "apple"}}},

		{"Windows, no card", gatherGPUWindows, map[string]answer{"powershell": {"", true}}, none},
		{"Windows, no card, as null", gatherGPUWindows, map[string]answer{"powershell": {"null", true}}, none},
		{"Windows, the probe failed", gatherGPUWindows, map[string]answer{"powershell": failed}, nil},
		{"Windows, not JSON", gatherGPUWindows, map[string]answer{"powershell": {"a warning", true}}, nil},
		{"Windows, a card without a name", gatherGPUWindows, map[string]answer{"powershell": {`{"Name":null}`, true}}, nil},

		{"Linux, no card", gatherGPULinux, map[string]answer{"lspci": {`00:00.0 "Host bridge" "Intel Corporation" "440FX"`, true}}, none},
		{"Linux, no lspci", gatherGPULinux, map[string]answer{}, nil},
		{"Linux, a card that cannot be read", gatherGPULinux, map[string]answer{"lspci": {`01:00.0 "VGA compatible controller"`, true}}, nil},
		{"Linux, only nvidia-smi", gatherGPULinux, map[string]answer{"nvidia-smi": {"Tesla T4, 16384, 535", true}},
			[]gpuInfo{{Name: "Tesla T4", Vendor: "nvidia", MemoryGB: 16, Driver: "535"}}},
	}
	prev := probeOutputOf
	t.Cleanup(func() { probeOutputOf = prev })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probeOutputOf = func(cmd string, _ ...string) (string, bool) {
				a := c.answers[cmd]
				return a.out, a.ok
			}
			if got := c.gather(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("gpus = %#v, want %#v", got, c.want)
			}
		})
	}
}

// What the real PowerShell prints for a class without an instance, and for a query
// that fails.
func TestAWindowsQueryThatFailsIsNotAnEmptyAnswer(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PowerShell's Get-CimInstance")
	}
	if _, err := exec.LookPath("powershell"); err != nil {
		t.Skip("no powershell")
	}
	// Like runOutputProbe, whose three seconds are too few for the first PowerShell of a
	// busy computer.
	ask := func(class string) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			`$g = Get-CimInstance `+class+` -ErrorAction Stop | Select-Object Name; ConvertTo-Json -InputObject $g -Compress`).CombinedOutput()
		return strings.TrimSpace(string(out)), err == nil
	}
	if out, ok := ask("Win32_VideoController -Filter \"Name='no such card'\""); !ok || (out != "" && out != "null") {
		t.Errorf("no instance: %q, %v, want nothing and success", out, ok)
	}
	if out, ok := ask("Win32_NoSuchClass"); ok {
		t.Errorf("a failed query: %q and success", out)
	}
}

func TestTokenRequestSaysThatThereIsNoCard(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		got.Store(payload)
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": "t", "expires_in": 3600})
	}))
	t.Cleanup(srv.Close)
	machineInfoMu.Lock()
	prev := machineInfoCache
	machineInfoMu.Unlock()
	t.Cleanup(func() {
		machineInfoMu.Lock()
		machineInfoCache = prev
		machineInfoMu.Unlock()
	})
	for name, c := range map[string]struct {
		gpus []gpuInfo
		want any
		sent bool
	}{
		"no card":   {[]gpuInfo{}, []any{}, true},
		"not known": {nil, nil, false},
		"a card":    {[]gpuInfo{{Name: "Apple M3", Vendor: "apple"}}, []any{map[string]any{"name": "Apple M3", "vendor": "apple"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			machineInfoMu.Lock()
			machineInfoCache = &MachineInfo{Architecture: "amd64", GPU: c.gpus}
			machineInfoMu.Unlock()
			cfg := &Config{AgentID: "agent-1", CommandSecret: "secret", TokenEndpoint: srv.URL}
			if _, err := NewWIFTokenSource(cfg).getOIDCToken(); err != nil {
				t.Fatal(err)
			}
			payload, _ := got.Load().(map[string]any)
			gpu, sent := payload["gpu"]
			if sent != c.sent || !reflect.DeepEqual(gpu, c.want) {
				t.Errorf("gpu = %#v (sent: %v), want %#v (sent: %v)", gpu, sent, c.want, c.sent)
			}
		})
	}
}
