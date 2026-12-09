package web

import "embed"

//go:embed index.html
var IndexHTML []byte

//go:embed assets
var AssetsFS embed.FS
