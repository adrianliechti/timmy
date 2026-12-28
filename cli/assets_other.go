//go:build !amd64

package cli

import _ "embed"

// The guest's root file system for ARM64 hosts, see assets_amd64.go.
//
//go:embed assets/guest-arm64.erofs.zst
var guestImage string
