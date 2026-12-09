package web

import "embed"

//go:embed index.html
var IndexHTML []byte

//go:embed privacy.html
var PrivacyHTML []byte

//go:embed terms.html
var TermsHTML []byte

//go:embed assets
var AssetsFS embed.FS
