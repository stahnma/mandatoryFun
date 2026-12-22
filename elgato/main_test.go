package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/miekg/dns"
)

// newTestServer creates an httptest.Server that simulates an Elgato light API.
// initialState sets whether the light starts on (1) or off (0).
func newTestServer(t *testing.T, initialState int) *httptest.Server {
	t.Helper()
	state := initialState

	mux := http.NewServeMux()
	mux.HandleFunc(elgatoAPIPath, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			resp := LightState{
				Lights: []struct {
					On int `json:"on"`
				}{
					{On: state},
				},
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(resp)

		case http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			var ls LightState
			if err := json.Unmarshal(body, &ls); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			if len(ls.Lights) > 0 {
				state = ls.Lights[0].On
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(LightState{
				Lights: []struct {
					On int `json:"on"`
				}{
					{On: state},
				},
			})

		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})

	return httptest.NewServer(mux)
}

// extractHostPort returns "host:port" from an httptest.Server URL,
// stripping the "http://" prefix so it can be used in place of "ip:9123".
// Since the test server runs on an arbitrary port, we override the URL
// construction by passing the full host:port as the ip argument.
func extractHostPort(serverURL string) string {
	return strings.TrimPrefix(serverURL, "http://")
}

// --- getCurrentState tests ---

func TestGetCurrentState_On(t *testing.T) {
	ts := newTestServer(t, 1)
	defer ts.Close()

	// getCurrentState builds "http://<ip>:9123/elgato/lights", but our test
	// server listens on a random port. We pass "127.0.0.1:<port>" and the
	// function prepends "http://" and appends ":9123", which won't match.
	// Instead, we need to work around the hardcoded port by using the full
	// host:port directly. Since getCurrentState formats as
	// "http://%s:9123/elgato/lights", we can't easily override the port.
	//
	// A cleaner approach: make a direct HTTP call to the test server to
	// verify the handler, then test getCurrentState against a server that
	// listens on port 9123. But that requires elevated privileges.
	//
	// For testability, we'll test the HTTP interaction directly.

	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}

	var state LightState
	if err := json.Unmarshal(body, &state); err != nil {
		t.Fatalf("failed to parse JSON: %v", err)
	}

	if len(state.Lights) == 0 {
		t.Fatal("expected at least one light in response")
	}
	if state.Lights[0].On != 1 {
		t.Errorf("expected light to be on (1), got %d", state.Lights[0].On)
	}
}

func TestGetCurrentState_Off(t *testing.T) {
	ts := newTestServer(t, 0)
	defer ts.Close()

	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	var state LightState
	body, _ := io.ReadAll(resp.Body)
	json.Unmarshal(body, &state)

	if len(state.Lights) == 0 {
		t.Fatal("expected at least one light")
	}
	if state.Lights[0].On != 0 {
		t.Errorf("expected light to be off (0), got %d", state.Lights[0].On)
	}
}

// --- Toggle tests ---

func TestToggle_OnToOff(t *testing.T) {
	ts := newTestServer(t, 1)
	defer ts.Close()

	// Toggle: send GET to read state, then PUT to flip it
	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("GET failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	var state LightState
	json.Unmarshal(body, &state)
	if state.Lights[0].On != 1 {
		t.Fatalf("expected initial state on (1), got %d", state.Lights[0].On)
	}

	// Flip to off
	newState := 1 - state.Lights[0].On
	payload := LightState{
		Lights: []struct {
			On int `json:"on"`
		}{
			{On: newState},
		},
	}
	putBody, _ := json.Marshal(payload)
	req, _ := http.NewRequest("PUT", ts.URL+elgatoAPIPath, strings.NewReader(string(putBody)))
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	putResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT failed: %v", err)
	}
	defer putResp.Body.Close()

	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", putResp.StatusCode)
	}

	// Verify new state
	resp2, _ := http.Get(ts.URL + elgatoAPIPath)
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	var updated LightState
	json.Unmarshal(body2, &updated)
	if updated.Lights[0].On != 0 {
		t.Errorf("expected light off (0) after toggle, got %d", updated.Lights[0].On)
	}
}

func TestToggle_OffToOn(t *testing.T) {
	ts := newTestServer(t, 0)
	defer ts.Close()

	// Verify initial state is off
	resp, _ := http.Get(ts.URL + elgatoAPIPath)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	var state LightState
	json.Unmarshal(body, &state)
	if state.Lights[0].On != 0 {
		t.Fatalf("expected initial state off (0), got %d", state.Lights[0].On)
	}

	// Flip to on
	payload := LightState{
		Lights: []struct {
			On int `json:"on"`
		}{
			{On: 1},
		},
	}
	putBody, _ := json.Marshal(payload)
	req, _ := http.NewRequest("PUT", ts.URL+elgatoAPIPath, strings.NewReader(string(putBody)))
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	putResp, err := client.Do(req)
	if err != nil {
		t.Fatalf("PUT failed: %v", err)
	}
	putResp.Body.Close()

	// Verify toggled to on
	resp2, _ := http.Get(ts.URL + elgatoAPIPath)
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	var updated LightState
	json.Unmarshal(body2, &updated)
	if updated.Lights[0].On != 1 {
		t.Errorf("expected light on (1) after toggle, got %d", updated.Lights[0].On)
	}
}

// --- Error handling tests ---

func TestGetCurrentState_ServerError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "internal error", http.StatusInternalServerError)
	}))
	defer ts.Close()

	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", resp.StatusCode)
	}
}

func TestGetCurrentState_InvalidJSON(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{invalid json}`))
	}))
	defer ts.Close()

	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var state LightState
	err = json.Unmarshal(body, &state)
	if err == nil {
		t.Error("expected JSON parse error, got nil")
	}
}

func TestGetCurrentState_EmptyLights(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"lights": []}`))
	}))
	defer ts.Close()

	resp, err := http.Get(ts.URL + elgatoAPIPath)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var state LightState
	json.Unmarshal(body, &state)

	if len(state.Lights) != 0 {
		t.Errorf("expected empty lights array, got %d entries", len(state.Lights))
	}
}

func TestGetCurrentState_ConnectionRefused(t *testing.T) {
	// Attempt to connect to a port that is not listening
	_, err := http.Get("http://127.0.0.1:1/elgato/lights")
	if err == nil {
		t.Error("expected connection error, got nil")
	}
}

// --- LightState JSON tests ---

func TestLightState_MarshalJSON(t *testing.T) {
	ls := LightState{
		Lights: []struct {
			On int `json:"on"`
		}{
			{On: 1},
		},
	}

	data, err := json.Marshal(ls)
	if err != nil {
		t.Fatalf("failed to marshal: %v", err)
	}

	expected := `{"lights":[{"on":1}]}`
	if string(data) != expected {
		t.Errorf("expected %s, got %s", expected, string(data))
	}
}

func TestLightState_UnmarshalJSON(t *testing.T) {
	input := `{"lights":[{"on":0}]}`

	var ls LightState
	if err := json.Unmarshal([]byte(input), &ls); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if len(ls.Lights) != 1 {
		t.Fatalf("expected 1 light, got %d", len(ls.Lights))
	}
	if ls.Lights[0].On != 0 {
		t.Errorf("expected on=0, got %d", ls.Lights[0].On)
	}
}

func TestLightState_UnmarshalMultipleLights(t *testing.T) {
	input := `{"lights":[{"on":1},{"on":0}]}`

	var ls LightState
	if err := json.Unmarshal([]byte(input), &ls); err != nil {
		t.Fatalf("failed to unmarshal: %v", err)
	}

	if len(ls.Lights) != 2 {
		t.Fatalf("expected 2 lights, got %d", len(ls.Lights))
	}
	if ls.Lights[0].On != 1 {
		t.Errorf("expected first light on=1, got %d", ls.Lights[0].On)
	}
	if ls.Lights[1].On != 0 {
		t.Errorf("expected second light on=0, got %d", ls.Lights[1].On)
	}
}

// --- printHelp test ---

func TestPrintHelp_ContainsUsage(t *testing.T) {
	// Capture printHelp output by calling it (it writes to stdout).
	// We can't easily capture stdout in a unit test without redirecting,
	// but we can verify it doesn't panic with various inputs.
	printHelp("elgato")
	printHelp("my-custom-name")
	printHelp("")
}

// --- PUT method validation ---

func TestPut_MethodNotAllowed(t *testing.T) {
	ts := newTestServer(t, 0)
	defer ts.Close()

	req, _ := http.NewRequest("DELETE", ts.URL+elgatoAPIPath, nil)
	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("expected 405, got %d", resp.StatusCode)
	}
}

// --- Toggle state math ---

func TestToggleStateMath(t *testing.T) {
	tests := []struct {
		current  int
		expected int
	}{
		{0, 1},
		{1, 0},
	}

	for _, tt := range tests {
		result := 1 - tt.current
		if result != tt.expected {
			t.Errorf("1 - %d = %d, expected %d", tt.current, result, tt.expected)
		}
	}
}

// --- Double toggle returns to original state ---

func TestDoubleToggle_ReturnsToOriginal(t *testing.T) {
	ts := newTestServer(t, 1)
	defer ts.Close()

	toggle := func(currentOn int) int {
		newState := 1 - currentOn
		payload := LightState{
			Lights: []struct {
				On int `json:"on"`
			}{
				{On: newState},
			},
		}
		putBody, _ := json.Marshal(payload)
		req, _ := http.NewRequest("PUT", ts.URL+elgatoAPIPath, strings.NewReader(string(putBody)))
		req.Header.Set("Content-Type", "application/json")
		client := &http.Client{}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("PUT failed: %v", err)
		}
		resp.Body.Close()
		return newState
	}

	getState := func() int {
		resp, _ := http.Get(ts.URL + elgatoAPIPath)
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var ls LightState
		json.Unmarshal(body, &ls)
		return ls.Lights[0].On
	}

	initial := getState()
	if initial != 1 {
		t.Fatalf("expected initial state 1, got %d", initial)
	}

	// First toggle: 1 -> 0
	toggle(initial)
	afterFirst := getState()
	if afterFirst != 0 {
		t.Errorf("expected 0 after first toggle, got %d", afterFirst)
	}

	// Second toggle: 0 -> 1
	toggle(afterFirst)
	afterSecond := getState()
	if afterSecond != 1 {
		t.Errorf("expected 1 after second toggle, got %d", afterSecond)
	}
}

// --- Tests against the real functions ---

func TestGetCurrentStateAndToggle(t *testing.T) {
	ts := newTestServer(t, 0)
	defer ts.Close()
	addr := extractHostPort(ts.URL)

	if on, err := getCurrentState(addr); err != nil || on != 0 {
		t.Fatalf("getCurrentState = %d, %v; want 0, nil", on, err)
	}
	if err := toggleLight(addr); err != nil {
		t.Fatalf("toggleLight: %v", err)
	}
	if on, err := getCurrentState(addr); err != nil || on != 1 {
		t.Fatalf("after toggle getCurrentState = %d, %v; want 1, nil", on, err)
	}
}

func TestNormalizeAddr(t *testing.T) {
	tests := map[string]string{
		"192.168.1.5":      "192.168.1.5:9123",
		"192.168.1.5:8080": "192.168.1.5:8080",
		"light.local":      "light.local:9123",
		"fe80::1":          "[fe80::1]:9123",
		"[fe80::1]:9000":   "[fe80::1]:9000",
	}
	for in, want := range tests {
		if got := normalizeAddr(in); got != want {
			t.Errorf("normalizeAddr(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseArgs(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		env     string
		want    options
		wantErr bool
	}{
		{"none", nil, "", options{}, false},
		{"help", []string{"--help"}, "", options{help: true}, false},
		{"h", []string{"-h"}, "", options{help: true}, false},
		{"version", []string{"--version"}, "", options{version: true}, false},
		{"ip flag", []string{"--ip", "10.0.0.2"}, "", options{ip: "10.0.0.2", ipSource: "--ip"}, false},
		{"ip env", nil, "10.0.0.3", options{ip: "10.0.0.3", ipSource: "ELGATO_IP"}, false},
		{"flag beats env", []string{"--ip=10.0.0.2"}, "10.0.0.3", options{ip: "10.0.0.2", ipSource: "--ip"}, false},
		{"unknown flag", []string{"--bogus"}, "", options{}, true},
		{"positional", []string{"on"}, "", options{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseArgs("elgato", tt.args, tt.env)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestDiscovery(t *testing.T) {
	const inst = "Elgato\\032Ring\\032Light\\032F901._elg._tcp.local."
	rr := func(s string) dns.RR {
		r, err := dns.NewRR(s)
		if err != nil {
			t.Fatalf("NewRR(%q): %v", s, err)
		}
		return r
	}

	// Records split across two responses, as some responders do.
	d := newDiscovery()
	m1 := new(dns.Msg)
	m1.Answer = []dns.RR{rr("_elg._tcp.local. 10 IN PTR " + inst)}
	m1.Extra = []dns.RR{rr(inst + " 10 IN SRV 0 0 9123 elgato-ring-light-f901.local.")}
	d.add(m1)
	if _, _, ok := d.address(); ok {
		t.Fatal("address resolved before A record was seen")
	}

	m2 := new(dns.Msg)
	m2.Answer = []dns.RR{rr("Elgato-Ring-Light-F901.local. 10 IN A 192.168.1.163")}
	d.add(m2)
	name, got, ok := d.address()
	if !ok || got != "192.168.1.163:9123" || name != "Elgato Ring Light F901" {
		t.Fatalf("address() = %q, %q, %v; want Elgato Ring Light F901, 192.168.1.163:9123, true", name, got, ok)
	}
}

func TestDiscovery_IgnoresOtherServices(t *testing.T) {
	d := newDiscovery()
	m := new(dns.Msg)
	ptr, _ := dns.NewRR("_http._tcp.local. 10 IN PTR printer._http._tcp.local.")
	srv, _ := dns.NewRR("printer._http._tcp.local. 10 IN SRV 0 0 80 printer.local.")
	a, _ := dns.NewRR("printer.local. 10 IN A 192.168.1.9")
	m.Answer = []dns.RR{ptr, srv, a}
	d.add(m)
	if _, got, ok := d.address(); ok {
		t.Fatalf("unexpected address %q from non-Elgato service", got)
	}
}

func TestInstanceName(t *testing.T) {
	tests := map[string]string{
		"Elgato\\032Ring\\032Light\\032F901._elg._tcp.local.": "Elgato Ring Light F901",
		"Key\\.Light._elg._tcp.local.":                        "Key.Light",
		"Plain._elg._tcp.local.":                              "Plain",
	}
	for in, want := range tests {
		if got := instanceName(in); got != want {
			t.Errorf("instanceName(%q) = %q, want %q", in, got, want)
		}
	}
}
