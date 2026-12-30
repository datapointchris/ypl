package handlers

import (
	"net/http"

	"github.com/datapointchris/ypl/api/wire"
)

// reportedVersion is the version a server reports: its release tag, or its
// image's tag where no release deployed it.
type reportedVersion struct {
	Version string `json:"version"`
}

// showVersion answers the version this server reports. A client refused for a
// field it sent reads it, to name both sides' versions.
func (h *Handlers) showVersion(w http.ResponseWriter, _ *http.Request) {
	wire.JSON(w, http.StatusOK, reportedVersion{Version: h.version})
}
