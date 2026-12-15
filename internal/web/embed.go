package web

import "embed"

// StaticFiles holds the embedded Vanilla HTML5/CSS3/JS frontend assets.
//
//go:embed static/*
var StaticFiles embed.FS
