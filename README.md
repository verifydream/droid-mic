# droid-mic

Lightweight, local-only Android-to-Ubuntu wireless microphone and Quick Dictate bridge.

- **Zero-install PWA** (Chrome Android) over local Wi-Fi HTTPS/WSS.
- **Pure Go 1.24 single binary** (`CGO_ENABLED=0`, no Android SDK, no Node build step).
- **Dual mode:**
  1. **PipeWire Virtual Mic** (`Droid_Wireless_Mic`, `Audio/Source/Virtual`, zero speaker feedback).
  2. **Quick Dictate Bridge** (Android Gboard voice typing → Ubuntu clipboard via `wl-copy` / `xclip`).

## Requirements (Ubuntu)

- PipeWire with PulseAudio compatibility (`pactl`, `pw-cat` + `pw-link`, or `pacat` fallback)
- Clipboard tool: `wl-copy` (Wayland) or `xclip` / `xsel` (X11)
- Optional (only if you enable `--allow-paste`): `ydotool` (Wayland) or `xdotool` (X11)

## Quick Start

```bash
make build
./bin/droid-mic
```

To install onto your `PATH` (defaults to `~/.local/bin/droid-mic`):

```bash
make install
droid-mic
```

Scan the QR code printed in the terminal with your Android phone on the same Wi-Fi network.

### First-Time TLS Warning in Chrome Android

`droid-mic` automatically generates a local self-signed ECDSA P-256 certificate in `~/.config/droid-mic/` (`0700` dir, `0600` key) with your LAN IP in its SAN. It regenerates automatically if your LAN IP changes or the cert nears expiry.

On first visit in Chrome Android, tap **Advanced → Proceed** to accept the local certificate.

### Multi-Device Setup (Laptop & Desktop PC)

Copy or `make install` the single binary onto each Ubuntu machine. Each machine generates its own TLS certificate and ephemeral pairing token on startup—no config files or cloud relay required.

## Selecting `Droid_Wireless_Mic`

Once `droid-mic` is running:
- Open Ubuntu **Settings → Sound → Input** and choose **Droid_Wireless_Mic**, or
- Select **Droid_Wireless_Mic** inside your STT app, browser voice input, or Whisper recorder.

No audio is routed to your speakers, avoiding feedback loops. When you press `Ctrl+C`, `droid-mic` stops `pw-cat` and unloads the PipeWire module cleanly with zero orphans.

## Quick Dictate & `--allow-paste` Safety

Switch to the **Dictate** tab in the phone PWA to type or dictate with Android Gboard Voice Typing and tap **Send & Copy**. Text is validated (UTF-8, max 64 KiB) and copied straight to your Ubuntu clipboard.

Auto-paste is **disabled by default** (`--allow-paste=false`). Enable it explicitly only when you want `droid-mic` to simulate `Ctrl+V` after copying:

```bash
droid-mic --allow-paste
```

## CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--port` | `8443` | HTTPS/WSS listen port |
| `--bind` | auto-detected LAN IPv4 | Bind address |
| `--sink-name` | `droid_mic` | PipeWire virtual source sink name |
| `--description` | `Droid_Wireless_Mic` | Human-readable mic description |
| `--allow-paste` | `false` | Allow simulated `Ctrl+V` after Quick Dictate copy |
| `--idle-timeout` | `10m` | Mute and disconnect inactive client |
| `--no-qr` | `false` | Disable ASCII QR code in terminal |

## Development

```bash
make vet
make test
make build
```
