# elgato

A command-line tool to toggle [Elgato Key Light](https://www.elgato.com/us/en/p/key-light) devices on your local network.

The tool uses mDNS to automatically discover the first Elgato Light on your network, then toggles it on or off.

## Usage

```
elgato                     # Toggle the light on or off
elgato --ip 192.168.1.50    # Skip discovery, use this light (host or host:port)
ELGATO_IP=192.168.1.50 elgato
elgato --help              # Show help message
elgato --version  # Show version info
```

## Building

```
make build
```

Cross-compile for other platforms:

```
make mac          # macOS (arm64 + amd64)
make linux        # Linux (arm64 + amd64)
make platforms    # All of the above
```

## Install

```
make install
```

This installs the binary to `/usr/local/bin`.

## How It Works

1. Discovers Elgato lights on the local network by sending a one-shot mDNS query for `_elg._tcp` services on each LAN interface (skipped when `--ip` or `ELGATO_IP` is set).
2. Queries the light's HTTP API (the advertised port, normally 9123) for its current state.
3. Sends a PUT request to flip the state (on → off, off → on).

## Troubleshooting (macOS)

If the light isn't found, or `--ip` fails with `no route to host`, macOS is
blocking local network access. Open **System Settings → Privacy & Security →
Local Network** and turn on the app you run `elgato` from (Terminal, iTerm2,
etc.), then restart that app. Apple's own tools like `curl` and `dig` are
exempt from this check, so they can reach the light even when `elgato` can't.
