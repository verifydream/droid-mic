package web

import "embed"

// Assets embeds the zero-build vanilla PWA files served by droid-mic.
//
//go:embed index.html manifest.json style.css app.js pcm-worklet.js
var Assets embed.FS
