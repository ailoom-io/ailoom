package web

import "embed"

// FS holds the static Web Dashboard assets embedded into the ailoom-hub binary.
//
//go:embed index.html style.css app.js js/*.js
var FS embed.FS
