package cli

import "net/http"

// A buildGuest is the guest that runs BuildKit for the builds of the
// daemon's clients.
type buildGuest struct{}

func (b *buildGuest) close() {}

func (d *daemon) legacyBuild(w http.ResponseWriter, r *http.Request) error {
	return notImplemented("the legacy builder")
}

func (d *daemon) pruneBuildCache(w http.ResponseWriter, r *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"CachesDeleted": []string{}, "SpaceReclaimed": 0})
	return nil
}

func (d *daemon) buildSession(w http.ResponseWriter, r *http.Request) error {
	return notImplemented("BuildKit")
}

func (d *daemon) buildGRPC(w http.ResponseWriter, r *http.Request) error {
	return notImplemented("BuildKit")
}
