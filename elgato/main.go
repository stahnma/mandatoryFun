package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

const (
	elgatoAPIPath = "/elgato/lights"
	elgatoPort    = 9123
)

var (
	version   string
	commit    string
	buildDate string
)

type LightState struct {
	Lights []struct {
		On int `json:"on"`
	} `json:"lights"`
}

// mdnsAddr is the IPv4 multicast group and port used by mDNS.
var mdnsAddr = &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

const elgatoService = "_elg._tcp.local."

// findElgatoLight discovers the first Elgato Light on the local network using mDNS.
// It returns the light's display name and "host:port" address, or an error if
// no light is found.
//
// It sends a one-shot ("legacy unicast", RFC 6762 §6.7) query from an ephemeral
// port instead of listening on UDP 5353. Responders answer such queries directly
// to the sending port, which avoids competing with the OS mDNS daemon for port
// 5353 (a problem on macOS, where multicast replies never reach the process).
func findElgatoLight(timeout time.Duration) (name, addr string, err error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return "", "", fmt.Errorf("failed to open UDP socket: %w", err)
	}
	defer conn.Close()

	query := new(dns.Msg)
	query.SetQuestion(elgatoService, dns.TypePTR)
	query.RecursionDesired = false
	packet, err := query.Pack()
	if err != nil {
		return "", "", fmt.Errorf("failed to build mDNS query: %w", err)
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
		// Wait up to a second for replies before re-sending the query.
		round := time.Now().Add(time.Second)
		if round.After(deadline) {
			round = deadline
		}
		conn.SetReadDeadline(round)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				break // timeout for this round
			}
			msg := new(dns.Msg)
			if err := msg.Unpack(buf[:n]); err != nil {
				continue
			}
			rec.add(msg)
			if name, addr, ok := rec.address(); ok {
				return name, addr, nil
			}
		}
	}

	return "", "", fmt.Errorf("no Elgato light found (try --ip or ELGATO_IP)")
}

// multicastInterfaces returns the up, non-loopback, multicast-capable interfaces
// that have an IPv4 address, so the query reaches every attached LAN.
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

// discovery accumulates mDNS records across responses until a light's
// service instance, SRV target/port, and IPv4 address are all known.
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
			if strings.EqualFold(r.Hdr.Name, elgatoService) {
				d.instances = append(d.instances, r.Ptr)
			}
		case *dns.SRV:
			d.srv[strings.ToLower(r.Hdr.Name)] = r
		case *dns.A:
			d.a[strings.ToLower(r.Hdr.Name)] = r.A
		}
	}
}

// address returns the display name and "ip:port" of the first fully resolved light.
func (d *discovery) address() (name, addr string, ok bool) {
	for _, inst := range d.instances {
		srv, ok := d.srv[strings.ToLower(inst)]
		if !ok {
			continue
		}
		if ip, ok := d.a[strings.ToLower(srv.Target)]; ok {
			return instanceName(inst), net.JoinHostPort(ip.String(), strconv.Itoa(int(srv.Port))), true
		}
	}
	return "", "", false
}

// instanceName turns a service instance such as
// "Elgato\032Ring\032Light._elg._tcp.local." into "Elgato Ring Light".
func instanceName(inst string) string {
	label := dns.SplitDomainName(inst)
	if len(label) == 0 {
		return inst
	}
	name := label[0]
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		if name[i] != '\\' || i+1 >= len(name) {
			b.WriteByte(name[i])
			continue
		}
		// \DDD is a decimal byte escape; \X is a literal X.
		if i+3 < len(name) {
			if n, err := strconv.Atoi(name[i+1 : i+4]); err == nil && n < 256 {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(name[i+1])
		i++
	}
	return b.String()
}

// normalizeAddr adds the default Elgato port to a host that has none.
func normalizeAddr(addr string) string {
	if _, _, err := net.SplitHostPort(addr); err == nil {
		return addr
	}
	return net.JoinHostPort(strings.Trim(addr, "[]"), strconv.Itoa(elgatoPort))
}

// getCurrentState retrieves the current on/off state of the Elgato Light.
// addr is "host:port". It returns 1 if the light is on, 0 if it is off, or an
// error if the state cannot be retrieved.
func getCurrentState(addr string) (int, error) {
	url := fmt.Sprintf("http://%s%s", addr, elgatoAPIPath)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return 0, fmt.Errorf("failed to get current state: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("unexpected response: %s", resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, fmt.Errorf("failed to read response body: %w", err)
	}

	var state LightState
	if err := json.Unmarshal(body, &state); err != nil {
		return 0, fmt.Errorf("failed to parse JSON: %w", err)
	}

	if len(state.Lights) > 0 {
		return state.Lights[0].On, nil
	}

	return 0, fmt.Errorf("no light state data available")
}

// toggleLight changes the Elgato Light's state from on to off or vice versa.
// It fetches the current state, determines the opposite state, and sends a request to update it.
// addr is "host:port".
func toggleLight(addr string) error {
	currentState, err := getCurrentState(addr)
	if err != nil {
		return fmt.Errorf("failed to get current state: %w", err)
	}

	newState := 1 - currentState

	url := fmt.Sprintf("http://%s%s", addr, elgatoAPIPath)
	payload := LightState{
		Lights: []struct {
			On int `json:"on"`
		}{
			{On: newState},
		},
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal JSON: %w", err)
	}

	req, err := http.NewRequest("PUT", url, bytes.NewBuffer(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected response: %s", resp.Status)
	}

	fmt.Printf("Light toggled to %s\n", map[int]string{0: "off", 1: "on"}[newState])
	return nil
}

// printHelp displays the usage instructions for the program.
func printHelp(programName string) {
	fmt.Printf(`Usage: %s [option]

This program finds the first Elgato Light on your network and toggles its state.

Options:
  --ip ADDR      Skip discovery and use this light (host or host:port).
                 Can also be set with the ELGATO_IP environment variable.
  --help         Show this help message.
  --version      Show program version.

Example usage:
  %s                     Toggles the light on or off
  %s --ip 192.168.1.50   Toggles the light at that address
  %s --help              Shows this message
`, programName, programName, programName, programName)
}

// options holds the parsed command-line settings.
type options struct {
	ip       string
	ipSource string // "--ip" or "ELGATO_IP" when ip is set
	help     bool
	version  bool
}

// parseArgs parses command-line arguments (without the program name).
// envIP is the value of ELGATO_IP, used when --ip is not given.
func parseArgs(programName string, args []string, envIP string) (options, error) {
	var opts options
	fs := flag.NewFlagSet(programName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.ip, "ip", "", "")
	fs.BoolVar(&opts.help, "help", false, "")
	fs.BoolVar(&opts.version, "version", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			opts.help = true
			return opts, nil
		}
		return opts, err
	}
	if fs.NArg() > 0 {
		return opts, fmt.Errorf("unexpected argument: %s", fs.Arg(0))
	}
	switch {
	case opts.ip != "":
		opts.ipSource = "--ip"
	case envIP != "":
		opts.ip, opts.ipSource = envIP, "ELGATO_IP"
	}
	return opts, nil
}

// main is the entry point of the program. It detects Elgato Lights and toggles their state.
func main() {
	programName := filepath.Base(os.Args[0])

	opts, err := parseArgs(programName, os.Args[1:], os.Getenv("ELGATO_IP"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", err)
		printHelp(programName)
		os.Exit(2)
	}
	if opts.help {
		printHelp(programName)
		return
	}
	if opts.version {
		fmt.Printf("Version: %s\nCommit: %s\nBuild Date: %s\n", version, commit, buildDate)
		return
	}

	var addr string
	if opts.ip != "" {
		addr = normalizeAddr(opts.ip)
		fmt.Printf("Using light at %s (from %s)\n", addr, opts.ipSource)
	} else {
		name, found, err := findElgatoLight(3 * time.Second)
		if err != nil {
			log.Fatalf("Error: %v", err)
		}
		addr = found
		fmt.Printf("Found %s at %s via mDNS\n", name, addr)
	}

	if err := toggleLight(addr); err != nil {
		log.Fatalf("Failed to toggle light: %v", err)
	}
}
