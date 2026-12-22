package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
)

const testUser = "testuser"

// fakeBridge simulates the parts of the Hue v1 API this program uses.
type fakeBridge struct {
	mu           sync.Mutex
	lights       map[string]*Light
	groups       map[string]*Group
	pairAttempts int
	pairAfter    int // link button "pressed" after this many attempts
}

func newFakeBridge() *fakeBridge {
	fb := &fakeBridge{lights: map[string]*Light{}, groups: map[string]*Group{}}
	add := func(id, name string, on bool) {
		l := &Light{Name: name, Type: "Extended color light"}
		l.State.On, l.State.Reachable = on, true
		fb.lights[id] = l
	}
	add("1", "Desk lamp", false)
	add("2", "Ceiling", true)
	add("3", "Kitchen", false) // same name as a room, on purpose
	add("4", "Floor lamp", false)
	fb.groups["1"] = &Group{Name: "Office", Type: "Room", Lights: []string{"1", "2"}}
	fb.groups["2"] = &Group{Name: "Kitchen", Type: "Room", Lights: []string{"3"}}
	fb.groups["3"] = &Group{Name: "Living room", Type: "Room", Lights: []string{"4"}}
	fb.refreshGroups()
	return fb
}

func (fb *fakeBridge) refreshGroups() {
	for id, g := range fb.groups {
		all, any := true, false
		ids := g.Lights
		if id == "0" {
			ids = nil
			for lid := range fb.lights {
				ids = append(ids, lid)
			}
		}
		for _, lid := range ids {
			on := fb.lights[lid].State.On
			all, any = all && on, any || on
		}
		g.State.AllOn, g.State.AnyOn = all, any
	}
}

func (fb *fakeBridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	if r.URL.Path == "/api" && r.Method == http.MethodPost {
		fb.pairAttempts++
		if fb.pairAttempts > fb.pairAfter {
			w.Write([]byte(`[{"success":{"username":"newuser"}}]`))
		} else {
			w.Write([]byte(`[{"error":{"type":101,"address":"","description":"link button not pressed"}}]`))
		}
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[0] != "api" {
		http.NotFound(w, r)
		return
	}
	if parts[1] != testUser {
		w.Write([]byte(`[{"error":{"type":1,"address":"/","description":"unauthorized user"}}]`))
		return
	}

	var body struct {
		On *bool `json:"on"`
	}
	if r.Method == http.MethodPut {
		json.NewDecoder(r.Body).Decode(&body)
	}

	switch {
	case r.Method == http.MethodGet && len(parts) == 3 && parts[2] == "lights":
		json.NewEncoder(w).Encode(fb.lights)
	case r.Method == http.MethodGet && len(parts) == 3 && parts[2] == "groups":
		json.NewEncoder(w).Encode(fb.groups)
	case r.Method == http.MethodPut && len(parts) == 5 && parts[2] == "lights" && parts[4] == "state":
		l, ok := fb.lights[parts[3]]
		if !ok {
			w.Write([]byte(`[{"error":{"type":3,"description":"resource not available"}}]`))
			return
		}
		l.State.On = *body.On
		fb.refreshGroups()
		w.Write([]byte(`[{"success":{}}]`))
	case r.Method == http.MethodPut && len(parts) == 5 && parts[2] == "groups" && parts[4] == "action":
		var ids []string
		if parts[3] == "0" {
			for id := range fb.lights {
				ids = append(ids, id)
			}
		} else if g, ok := fb.groups[parts[3]]; ok {
			ids = g.Lights
		} else {
			w.Write([]byte(`[{"error":{"type":3,"description":"resource not available"}}]`))
			return
		}
		for _, id := range ids {
			fb.lights[id].State.On = *body.On
		}
		fb.refreshGroups()
		w.Write([]byte(`[{"success":{}}]`))
	default:
		http.NotFound(w, r)
	}
}

func (fb *fakeBridge) on(id string) bool {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	return fb.lights[id].State.On
}

// startBridge runs a fake bridge and points config/env at it.
func startBridge(t *testing.T) (*fakeBridge, string) {
	t.Helper()
	fb := newFakeBridge()
	srv := httptest.NewServer(fb)
	t.Cleanup(srv.Close)
	addr := strings.TrimPrefix(srv.URL, "http://")
	t.Setenv("HUE_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	t.Setenv("HUE_BRIDGE", addr)
	t.Setenv("HUE_USERNAME", testUser)
	return fb, addr
}

func runCLI(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	code := run("hue", args, &out, &errb)
	return code, out.String(), errb.String()
}

func TestOnOffLight(t *testing.T) {
	fb, _ := startBridge(t)

	if code, out, errs := runCLI("on", "desk LAMP"); code != 0 {
		t.Fatalf("on failed: %d %s %s", code, out, errs)
	}
	if !fb.on("1") {
		t.Error("Desk lamp should be on")
	}
	if code, _, errs := runCLI("off", "1"); code != 0 {
		t.Fatalf("off by ID failed: %s", errs)
	}
	if fb.on("1") {
		t.Error("Desk lamp should be off")
	}
}

func TestMultipleTargets(t *testing.T) {
	fb, _ := startBridge(t)
	code, out, errs := runCLI("on", "Desk lamp", "Floor lamp")
	if code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	if !fb.on("1") || !fb.on("4") {
		t.Error("both lamps should be on")
	}
	if !strings.Contains(out, "Desk lamp → on") || !strings.Contains(out, "Floor lamp → on") {
		t.Errorf("unexpected output: %q", out)
	}
}

func TestRoom(t *testing.T) {
	fb, _ := startBridge(t)
	if code, _, errs := runCLI("on", "office"); code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	if !fb.on("1") || !fb.on("2") {
		t.Error("office lights should be on")
	}
}

func TestToggle(t *testing.T) {
	fb, _ := startBridge(t)
	// Office has one light on, so the room counts as on and toggles off.
	if code, _, errs := runCLI("toggle", "Office"); code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	if fb.on("1") || fb.on("2") {
		t.Error("office should be off after toggle")
	}
	runCLI("toggle", "Office")
	if !fb.on("1") || !fb.on("2") {
		t.Error("office should be on after second toggle")
	}
}

func TestAll(t *testing.T) {
	fb, _ := startBridge(t)
	if code, _, errs := runCLI("off", "all"); code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	for id := range fb.lights {
		if fb.on(id) {
			t.Errorf("light %s should be off", id)
		}
	}
}

func TestAmbiguousName(t *testing.T) {
	fb, _ := startBridge(t)
	code, _, errs := runCLI("on", "Kitchen")
	if code == 0 || !strings.Contains(errs, "prefix") {
		t.Fatalf("expected ambiguity error, got %d %q", code, errs)
	}
	if code, _, errs := runCLI("on", "room:kitchen"); code != 0 {
		t.Fatalf("room: prefix failed: %s", errs)
	}
	if !fb.on("3") {
		t.Error("kitchen light should be on")
	}
	if code, _, errs := runCLI("off", "light:Kitchen"); code != 0 {
		t.Fatalf("light: prefix failed: %s", errs)
	}
	if fb.on("3") {
		t.Error("kitchen light should be off")
	}
}

func TestUnknownTargetChangesNothing(t *testing.T) {
	fb, _ := startBridge(t)
	code, _, errs := runCLI("on", "Desk lamp", "Garage")
	if code == 0 || !strings.Contains(errs, `"Garage"`) {
		t.Fatalf("expected not-found error, got %d %q", code, errs)
	}
	if fb.on("1") {
		t.Error("no lights should change when a target is unknown")
	}
}

func TestList(t *testing.T) {
	startBridge(t)
	code, out, errs := runCLI("list")
	if code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	for _, want := range []string{"Desk lamp", "Ceiling", "Office", "partly on", "Living room"} {
		if !strings.Contains(out, want) {
			t.Errorf("list output missing %q:\n%s", want, out)
		}
	}
}

func TestBadUsername(t *testing.T) {
	startBridge(t)
	t.Setenv("HUE_USERNAME", "wrong")
	code, _, errs := runCLI("list")
	if code != 1 || !strings.Contains(errs, "pair") {
		t.Fatalf("expected re-pair hint, got %d %q", code, errs)
	}
}

func TestNotPaired(t *testing.T) {
	startBridge(t)
	t.Setenv("HUE_USERNAME", "")
	code, _, errs := runCLI("list")
	if code != 1 || !strings.Contains(errs, "hue pair") {
		t.Fatalf("expected pair hint, got %d %q", code, errs)
	}
}

func TestPairSavesConfig(t *testing.T) {
	fb, addr := startBridge(t)
	fb.pairAfter = 2
	user, err := Pair(addr, 5*time.Second, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if user != "newuser" || fb.pairAttempts != 3 {
		t.Errorf("got user %q after %d attempts", user, fb.pairAttempts)
	}

	path, _ := configPath()
	if err := saveConfig(path, Config{Bridge: addr, Username: user}); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil || cfg.Bridge != addr || cfg.Username != "newuser" {
		t.Errorf("config round-trip: %+v %v", cfg, err)
	}
}

func TestPairTimeout(t *testing.T) {
	fb, addr := startBridge(t)
	fb.pairAfter = 1 << 30
	if _, err := Pair(addr, 30*time.Millisecond, 10*time.Millisecond); err == nil ||
		!strings.Contains(err.Error(), "link button") {
		t.Fatalf("expected timeout, got %v", err)
	}
}

func TestConfigUsedWhenNoEnv(t *testing.T) {
	fb, addr := startBridge(t)
	t.Setenv("HUE_BRIDGE", "")
	t.Setenv("HUE_USERNAME", "")
	path, _ := configPath()
	saveConfig(path, Config{Bridge: addr, Username: testUser})
	if code, _, errs := runCLI("on", "Ceiling", "Desk lamp"); code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	if !fb.on("1") {
		t.Error("Desk lamp should be on")
	}
}

func TestParseArgs(t *testing.T) {
	tests := []struct {
		args    []string
		wantErr bool
		cmd     string
	}{
		{[]string{"on", "x"}, false, "on"},
		{[]string{"--bridge", "1.2.3.4", "OFF", "x", "y"}, false, "off"},
		{[]string{"list"}, false, "list"},
		{[]string{"pair"}, false, "pair"},
		{[]string{}, true, ""},
		{[]string{"on"}, true, ""},
		{[]string{"list", "x"}, true, ""},
		{[]string{"explode"}, true, ""},
		{[]string{"--nope"}, true, ""},
	}
	for _, tt := range tests {
		opts, err := parseArgs("hue", tt.args)
		if (err != nil) != tt.wantErr {
			t.Errorf("%v: err = %v, wantErr %v", tt.args, err, tt.wantErr)
		}
		if !tt.wantErr && opts.command != tt.cmd {
			t.Errorf("%v: command = %q, want %q", tt.args, opts.command, tt.cmd)
		}
	}
	if opts, _ := parseArgs("hue", []string{"--help"}); !opts.help {
		t.Error("--help not parsed")
	}
}

func TestSortedIDs(t *testing.T) {
	got := sortedIDs(map[string]int{"10": 0, "2": 0, "1": 0})
	if strings.Join(got, ",") != "1,2,10" {
		t.Errorf("got %v", got)
	}
}

func TestDiscovery(t *testing.T) {
	msg := new(dns.Msg)
	inst := "Hue Bridge - 1A2B3C." + hueService
	msg.Answer = []dns.RR{&dns.PTR{Hdr: dns.RR_Header{Name: hueService, Rrtype: dns.TypePTR}, Ptr: inst}}
	msg.Extra = []dns.RR{
		&dns.SRV{Hdr: dns.RR_Header{Name: inst, Rrtype: dns.TypeSRV}, Target: "bridge.local.", Port: 443},
		&dns.A{Hdr: dns.RR_Header{Name: "bridge.local.", Rrtype: dns.TypeA}, A: net.ParseIP("192.168.1.20")},
	}
	d := newDiscovery()
	d.add(msg)
	addr, ok := d.address()
	if !ok || addr != "192.168.1.20" {
		t.Errorf("got %q, %v", addr, ok)
	}

	other := newDiscovery()
	msg.Answer[0].(*dns.PTR).Hdr.Name = "_elg._tcp.local."
	other.add(msg)
	if _, ok := other.address(); ok {
		t.Error("should ignore other services")
	}
}

func TestRoomByID(t *testing.T) {
	fb, _ := startBridge(t)
	if code, _, errs := runCLI("on", "room:3"); code != 0 {
		t.Fatalf("failed: %s", errs)
	}
	if !fb.on("4") || fb.on("3") {
		t.Error("room:3 should turn on Living room only")
	}
}
