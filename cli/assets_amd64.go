package cli

import _ "embed"

// The guest's root file system is Alpine with BuildKit, crun and tini, for the
// host's processor, whose programs Roomette runs fastest.
// internal/guest/build.sh builds it with Docker from the Dockerfile there
// and compresses it. The guest gets the image's bytes: what it reads is
// decompressed here, from the executable.
//
//go:embed assets/guest-amd64.erofs.zst
var guestImage string
