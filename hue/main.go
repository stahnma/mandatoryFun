package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

var (
	version   string
	commit    string
	buildDate string
)

// ---------------------------------------------------------------------------
// Configuration
// ---------------------------------------------------------------------------

// Config is what `hue pair` saves: the bridge address and the API username
// (the bridge calls it a "username"; it is really an app key).
type Config struct {
	Bridge   string `json:"bridge"`
	Username string `json:"username"`
}

// configPath returns $XDG_CONFIG_HOME/hue/config.json, or ~/.config/hue/config.json.
func configPath() (string, error) {
	if p := os.Getenv("HUE_CONFIG"); p != "" {
		return p, nil
	}
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "hue", "config.json"), nil
}

func loadConfig(path string) (Config, error) {
	var c Config
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("parsing %s: %w", path, err)
	}
	return c, nil
}

func saveConfig(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0o600)
}

// ---------------------------------------------------------------------------
// Hue bridge API (v1, local HTTP)
// ---------------------------------------------------------------------------

type Light struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	State struct {
		On        bool `json:"on"`
		Bri       int  `json:"bri"`
		Reachable bool `json:"reachable"`
	} `json:"state"`
}

type Group struct {
	Name   string   `json:"name"`
	Type   string   `json:"type"` // Room, Zone, LightGroup, Entertainment, ...
	Lights []string `json:"lights"`
	State  struct {
		AllOn bool `json:"all_on"`
		AnyOn bool `json:"any_on"`
	} `json:"state"`
}

// apiResult is one element of the array the bridge returns for writes.
type apiResult struct {
	Success map[string]any `json:"success"`
	Error   *struct {
		Type        int    `json:"type"`
		Address     string `json:"address"`
		Description string `json:"description"`
	} `json:"error"`
}

// Client talks to one bridge with one username.
type Client struct {
	Bridge   string // host or host:port
	Username string
	HTTP     *http.Client
}

func NewClient(bridge, username string) *Client {
	return &Client{Bridge: bridge, Username: username, HTTP: &http.Client{Timeout: 5 * time.Second}}
}

func (c *Client) url(path string) string {
	return fmt.Sprintf("http://%s/api/%s%s", c.Bridge, c.Username, path)
}

func (c *Client) get(path string, out any) error {
	resp, err := c.HTTP.Get(c.url(path))
	if err != nil {
		return fmt.Errorf("contacting bridge: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response: %s", resp.Status)
	}
	// An auth failure comes back as 200 with an error array instead of an object.
	if len(body) > 0 && body[0] == '[' {
		if err := resultsError(body); err != nil {
			return err
		}
	}
	return json.Unmarshal(body, out)
}

func (c *Client) put(path string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPut, c.url(path), bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("contacting bridge: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response: %s", resp.Status)
	}
	return resultsError(body)
}

// resultsError returns the first error in a bridge result array, if any.
func resultsError(body []byte) error {
	var results []apiResult
	if err := json.Unmarshal(body, &results); err != nil {
		return fmt.Errorf("parsing bridge response: %w", err)
	}
	for _, r := range results {
		if r.Error != nil {
			if r.Error.Type == 1 {
				return fmt.Errorf("bridge rejected the username (run `hue pair` again)")
			}
			return fmt.Errorf("bridge error %d: %s", r.Error.Type, r.Error.Description)
		}
	}
	return nil
}

func (c *Client) Lights() (map[string]Light, error) {
	var out map[string]Light
	return out, c.get("/lights", &out)
}

func (c *Client) Groups() (map[string]Group, error) {
	var out map[string]Group
	return out, c.get("/groups", &out)
}

func (c *Client) SetLight(id string, on bool) error {
	return c.put("/lights/"+id+"/state", map[string]bool{"on": on})
}

func (c *Client) SetGroup(id string, on bool) error {
	return c.put("/groups/"+id+"/action", map[string]bool{"on": on})
}

// Pair asks the bridge for a new username. The bridge accepts this only for 30
// seconds after its link button is pressed, so Pair retries every poll until
// it succeeds or wait has passed.
func Pair(bridge string, wait time.Duration, poll time.Duration) (string, error) {
	host, _ := os.Hostname()
	if i := strings.IndexByte(host, '.'); i > 0 {
		host = host[:i]
	}
	devicetype := "hue-cli#" + host
	if len(devicetype) > 40 {
		devicetype = devicetype[:40]
	}
	payload, _ := json.Marshal(map[string]string{"devicetype": devicetype})
	client := &http.Client{Timeout: 5 * time.Second}

	deadline := time.Now().Add(wait)
	for {
		resp, err := client.Post("http://"+bridge+"/api", "application/json", bytes.NewReader(payload))
		if err != nil {
			return "", fmt.Errorf("contacting bridge: %w", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return "", err
		}
		var results []apiResult
		if err := json.Unmarshal(body, &results); err != nil {
			return "", fmt.Errorf("parsing bridge response: %w", err)
		}
		for _, r := range results {
			if u, ok := r.Success["username"].(string); ok {
				return u, nil
			}
			if r.Error != nil && r.Error.Type != 101 { // 101 = link button not pressed
				return "", fmt.Errorf("bridge error %d: %s", r.Error.Type, r.Error.Description)
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timed out waiting for the link button to be pressed")
		}
		time.Sleep(poll)
	}
}

// ---------------------------------------------------------------------------
// Resolving what the user typed into lights and groups
// ---------------------------------------------------------------------------

// Target is one light or group to act on.
type Target struct {
	Kind string // "light" or "group"
	ID   string
	Name string
	On   bool // current state (for groups: any light on)
}

// resolveTargets maps names/IDs to lights or groups. Matching is
// case-insensitive on name, or exact on ID (bare IDs are lights). "all" means every light (group 0).
// Prefix with "light:" or "group:" (or "room:"/"zone:") to disambiguate.
func resolveTargets(args []string, lights map[string]Light, groups map[string]Group) ([]Target, error) {
	var out []Target
	for _, arg := range args {
		kind, name := "", arg
		if i := strings.IndexByte(arg, ':'); i > 0 {
			switch strings.ToLower(arg[:i]) {
			case "light":
				kind, name = "light", arg[i+1:]
			case "group", "room", "zone":
				kind, name = "group", arg[i+1:]
			}
		}

		if kind == "" && strings.EqualFold(name, "all") {
			anyOn := false
			for _, l := range lights {
				anyOn = anyOn || l.State.On
			}
			out = append(out, Target{Kind: "group", ID: "0", Name: "all lights", On: anyOn})
			continue
		}

		var matches []Target
		if kind != "group" {
			for id, l := range lights {
				if id == name || strings.EqualFold(l.Name, name) {
					matches = append(matches, Target{Kind: "light", ID: id, Name: l.Name, On: l.State.On})
				}
			}
		}
		if kind != "light" {
			for id, g := range groups {
				// Light and group IDs overlap, so a bare number means a light;
				// use room:<id> to pick a group by ID.
				if (kind == "group" && id == name) || strings.EqualFold(g.Name, name) {
					matches = append(matches, Target{Kind: "group", ID: id, Name: g.Name, On: g.State.AnyOn})
				}
			}
		}

		switch len(matches) {
		case 0:
			return nil, fmt.Errorf("no light or room named %q (try `hue list`)", arg)
		case 1:
			out = append(out, matches[0])
		default:
			return nil, fmt.Errorf("%q matches more than one light/room; prefix it with light: or room:", arg)
		}
	}
	return out, nil
}

// apply turns each target on, off, or (action == "toggle") to the opposite state.
func apply(c *Client, targets []Target, action string, w io.Writer) error {
	var errs []error
	for _, t := range targets {
		on := action == "on"
		if action == "toggle" {
			on = !t.On
		}
		var err error
		if t.Kind == "group" {
			err = c.SetGroup(t.ID, on)
		} else {
			err = c.SetLight(t.ID, on)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.Name, err))
			continue
		}
		fmt.Fprintf(w, "%s → %s\n", t.Name, onOff(on))
	}
	return errors.Join(errs...)
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// sortedIDs returns map keys sorted numerically (bridge IDs are numeric strings).
func sortedIDs[V any](m map[string]V) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, errA := strconv.Atoi(ids[i])
		b, errB := strconv.Atoi(ids[j])
		if errA == nil && errB == nil {
			return a < b
		}
		return ids[i] < ids[j]
	})
	return ids
}

func printList(w io.Writer, lights map[string]Light, groups map[string]Group) {
	fmt.Fprintln(w, "Lights:")
	for _, id := range sortedIDs(lights) {
		l := lights[id]
		state := onOff(l.State.On)
		if !l.State.Reachable {
			state += " (unreachable)"
		}
		fmt.Fprintf(w, "  %3s  %-28s %s\n", id, l.Name, state)
	}
	fmt.Fprintln(w, "\nRooms & zones:")
	for _, id := range sortedIDs(groups) {
		g := groups[id]
		if g.Type == "Entertainment" {
			continue
		}
		state := "off"
		switch {
		case g.State.AllOn:
			state = "on"
		case g.State.AnyOn:
			state = "partly on"
		}
		fmt.Fprintf(w, "  %3s  %-28s %-10s %s, %d lights\n", id, g.Name, state, g.Type, len(g.Lights))
	}
}

// ---------------------------------------------------------------------------
// Bridge discovery over mDNS
// ---------------------------------------------------------------------------

var mdnsAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

const hueService = "_hue._tcp.local."

// findBridge discovers the first Hue bridge on the local network using a
// one-shot mDNS query (RFC 6762 §6.7) sent from an ephemeral port, so it does
// not fight the OS mDNS daemon for port 5353.
func findBridge(timeout time.Duration) (string, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", fmt.Errorf("failed to open UDP socket: %w", err)
	}
	defer conn.Close()

	query := new(dns.Msg)
	query.SetQuestion(hueService, dns.TypePTR)
	query.RecursionDesired = false
	packet, err := query.Pack()
	if err != nil {
		return "", fmt.Errorf("failed to build mDNS query: %w", err)
	}

	pc := ipv4.NewPacketConn(conn)
	ifaces := multicastInterfaces()
	send := func() {
		if len(ifaces) == 0 {
			conn.WriteToUDP(packet, mdnsAddr)
			return
		}
		for i := range ifaces {
			if err := pc.SetMulticastInterface(&ifaces[i]); err != nil {
				continue
			}
			pc.WriteTo(packet, nil, mdnsAddr)
		}
	}

	deadline := time.Now().Add(timeout)
	rec := newDiscovery()
	buf := make([]byte, 9000)
	for time.Now().Before(deadline) {
		send()
		round := time.Now().Add(time.Second)
		if round.After(deadline) {
			round = deadline
		}
		conn.SetReadDeadline(round)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				break
			}
			msg := new(dns.Msg)
			if err := msg.Unpack(buf[:n]); err != nil {
				continue
			}
			rec.add(msg)
			if addr, ok := rec.address(); ok {
				return addr, nil
			}
		}
	}
	return "", fmt.Errorf("no Hue bridge found (try --bridge or HUE_BRIDGE)")
}

func multicastInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, ifi := range all {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagMulticast == 0 ||
			ifi.Flags&net.FlagLoopback != 0 || ifi.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil {
				out = append(out, ifi)
				break
			}
		}
	}
	return out
}

// discovery accumulates mDNS records until a bridge's service instance,
// SRV target, and IPv4 address are all known.
type discovery struct {
	instances []string
	srv       map[string]*dns.SRV
	a         map[string]net.IP
}

func newDiscovery() *discovery {
	return &discovery{srv: map[string]*dns.SRV{}, a: map[string]net.IP{}}
}

func (d *discovery) add(msg *dns.Msg) {
	records := append(append(append([]dns.RR{}, msg.Answer...), msg.Ns...), msg.Extra...)
	for _, rr := range records {
		switch r := rr.(type) {
		case *dns.PTR:
			if strings.EqualFold(r.Hdr.Name, hueService) {
				d.instances = append(d.instances, strings.ToLower(r.Ptr))
			}
		case *dns.SRV:
			d.srv[strings.ToLower(r.Hdr.Name)] = r
		case *dns.A:
			d.a[strings.ToLower(r.Hdr.Name)] = r.A
		}
	}
}

// address returns the bridge's IP. The v1 API is served on port 80, not the
// (HTTPS) port advertised in the SRV record, so only the IP is used.
func (d *discovery) address() (string, bool) {
	for _, inst := range d.instances {
		srv, ok := d.srv[inst]
		if !ok {
			continue
		}
		if ip, ok := d.a[strings.ToLower(srv.Target)]; ok {
			return ip.String(), true
		}
	}
	return "", false
}

// ---------------------------------------------------------------------------
// Command line
// ---------------------------------------------------------------------------

func printHelp(w io.Writer, name string) {
	fmt.Fprintf(w, `Usage: %[1]s [options] <command> [lights or rooms...]

Turn Philips Hue lights and rooms on or off.

Commands:
  pair                 Pair with the bridge (press its link button first).
  list                 Show lights and rooms with their IDs and state.
  on <target>...       Turn targets on.
  off <target>...      Turn targets off.
  toggle <target>...   Flip each target (a room counts as on if any light is on).

A target is a light or room name (case-insensitive), a light ID from "list",
or "all". Quote names with spaces. If a light and a room share a name, prefix
it: light:Desk or room:Office. Use room:<id> to pick a room by ID.

Options:
  --bridge ADDR   Bridge address (default: saved config, HUE_BRIDGE, or mDNS).
  --help          Show this help message.
  --version       Show program version.

Examples:
  %[1]s pair
  %[1]s list
  %[1]s on Office
  %[1]s off "Desk lamp" 3 room:Kitchen
  %[1]s toggle all
`, name)
}

type options struct {
	bridge  string
	help    bool
	version bool
	command string
	args    []string
}

func parseArgs(name string, args []string) (options, error) {
	var opts options
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.bridge, "bridge", "", "")
	fs.BoolVar(&opts.help, "help", false, "")
	fs.BoolVar(&opts.version, "version", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opts.help = true
			return opts, nil
		}
		return opts, err
	}
	if opts.help || opts.version {
		return opts, nil
	}
	if fs.NArg() == 0 {
		return opts, fmt.Errorf("no command given")
	}
	opts.command = strings.ToLower(fs.Arg(0))
	opts.args = fs.Args()[1:]
	switch opts.command {
	case "pair", "list":
		if len(opts.args) > 0 {
			return opts, fmt.Errorf("%s takes no arguments", opts.command)
		}
	case "on", "off", "toggle":
		if len(opts.args) == 0 {
			return opts, fmt.Errorf("%s needs at least one light or room (or \"all\")", opts.command)
		}
	default:
		return opts, fmt.Errorf("unknown command: %s", opts.command)
	}
	return opts, nil
}

func run(name string, argv []string, stdout, stderr io.Writer) int {
	opts, err := parseArgs(name, argv)
	if err != nil {
		fmt.Fprintf(stderr, "Error: %v\n\n", err)
		printHelp(stderr, name)
		return 2
	}
	if opts.help {
		printHelp(stdout, name)
		return 0
	}
	if opts.version {
		fmt.Fprintf(stdout, "Version: %s\nCommit: %s\nBuild Date: %s\n", version, commit, buildDate)
		return 0
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "Error: %v\n", err)
		return 1
	}

	path, err := configPath()
	if err != nil {
		return fail(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		return fail(err)
	}

	// Precedence: --bridge, then HUE_BRIDGE, then saved config, then mDNS.
	bridge := opts.bridge
	if bridge == "" {
		bridge = os.Getenv("HUE_BRIDGE")
	}
	if bridge == "" {
		bridge = cfg.Bridge
	}
	if bridge == "" {
		fmt.Fprintln(stderr, "Looking for a Hue bridge...")
		if bridge, err = findBridge(5 * time.Second); err != nil {
			return fail(err)
		}
	}

	if opts.command == "pair" {
		fmt.Fprintf(stdout, "Press the link button on the bridge at %s (waiting up to 60s)...\n", bridge)
		username, err := Pair(bridge, 60*time.Second, 2*time.Second)
		if err != nil {
			return fail(err)
		}
		if err := saveConfig(path, Config{Bridge: bridge, Username: username}); err != nil {
			return fail(err)
		}
		fmt.Fprintf(stdout, "Paired. Saved to %s\n", path)
		return 0
	}

	username := os.Getenv("HUE_USERNAME")
	if username == "" {
		username = cfg.Username
	}
	if username == "" {
		return fail(fmt.Errorf("not paired with a bridge yet; run `%s pair` first", name))
	}

	c := NewClient(bridge, username)
	lights, err := c.Lights()
	if err != nil {
		return fail(err)
	}
	groups, err := c.Groups()
	if err != nil {
		return fail(err)
	}

	if opts.command == "list" {
		printList(stdout, lights, groups)
		return 0
	}

	targets, err := resolveTargets(opts.args, lights, groups)
	if err != nil {
		return fail(err)
	}
	if err := apply(c, targets, opts.command, stdout); err != nil {
		return fail(err)
	}
	return 0
}

func main() {
	os.Exit(run(filepath.Base(os.Args[0]), os.Args[1:], os.Stdout, os.Stderr))
}
