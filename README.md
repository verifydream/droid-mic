# droid-mic

Lightweight, local-only Android-to-Ubuntu wireless microphone and Quick Dictate bridge.

- **Zero-install PWA** (Chrome Android) over local Wi-Fi HTTPS/WSS.
- **Single Go binary** (no CGo, no Android SDK, no Node build step).
- **Dual mode:**
  1. PipeWire `Audio/Source/Virtual` mic (`Droid_Wireless_Mic`) with zero speaker feedback.
  2. Quick Dictate bridge (Android voice typing → Ubuntu clipboard via `wl-copy` / `xclip`).

Status: initial scaffold (implementation tracked on branch `feat/mvp-pwa-pipewire-mic`).
