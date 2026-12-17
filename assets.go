// Package cndbgo provides the assets bundled with cndbgo.
package cndbgo

import _ "embed"

//go:embed server/www/manifest.json
var ManifestJSON string

//go:embed server/www/get
var BootstrapScript string

//go:embed assets/libkdf_shim-linux-arm64.so
var KDFShimARM64 string

//go:embed assets/openssl_kdf_shim.c
var KDFShimC string

//go:embed assets/openssl_kdf_shim.map
var KDFShimMap string

var (
	KDFShimLinuxARM64    = KDFShimARM64
	KDFShimSource        = KDFShimC
	KDFShimVersionScript = KDFShimMap
)
