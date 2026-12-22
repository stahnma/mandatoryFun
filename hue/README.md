# hue

A command-line tool to turn [Philips Hue](https://www.philips-hue.com/) lights and rooms on and off.

It finds your Hue bridge on the local network with mDNS and talks to it over the bridge's local API.

## Setup

Pair once. Press the round link button on the bridge, then run:

```
hue pair
```

This saves the bridge address and an API key to `~/.config/hue/config.json`.

## Usage

```
hue list                          # Lights and rooms, with IDs and state
hue on Office                     # Turn on a room
hue off "Desk lamp" "Floor lamp"  # Several lights at once
hue off 3                         # A light by ID
hue toggle all                    # Every light on the bridge
hue on room:Kitchen               # Pick the room when a light has the same name
hue on room:2                     # A room by ID
hue --bridge 192.168.1.20 list    # Skip discovery
```

Names are case-insensitive. A bare number is a light ID. `toggle` treats a room as on if any of its lights are on.

| Setting       | Flag       | Environment    | Saved by `pair` |
|---------------|------------|----------------|-----------------|
| Bridge        | `--bridge` | `HUE_BRIDGE`   | yes             |
| API key       |            | `HUE_USERNAME` | yes             |
| Config file   |            | `HUE_CONFIG`   |                 |

## Building

```
make build
make platforms    # macOS and Linux, arm64 + amd64
make install      # to /usr/local/bin
make test
```

## Troubleshooting (macOS)

If the bridge isn't found or requests fail with `no route to host`, open **System Settings → Privacy & Security → Local Network** and turn on the app you run `hue` from (Terminal, iTerm2, etc.), then restart that app.
