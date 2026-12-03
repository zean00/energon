// Package web embeds the static dashboard assets served by energon.
package web

import "embed"

// Assets holds the embedded HTML, CSS, and JavaScript dashboard files.
//
//go:embed index.html login.html style.css app.js
var Assets embed.FS
