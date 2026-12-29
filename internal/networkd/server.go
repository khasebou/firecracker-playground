package networkd

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
)

// Serve listens on a Unix socket at socketPath and serves the slot
// acquire/release API - the same "plain HTTP over a UDS" shape used for
// the Firecracker API socket and vmdaemon's vsock listener elsewhere in this
// project, just with a Unix socket instead of vsock since this is a
// host-to-host call, not host-to-guest.
func Serve(socketPath string, pool *Pool) error {
	_ = os.Remove(socketPath) // stale leftover safety, same reasoning as elsewhere
	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /slots/acquire", func(w http.ResponseWriter, r *http.Request) {
		slot, err := pool.Acquire()
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, err)
			return
		}
		writeJSON(w, http.StatusOK, slot.Info())
	})
	mux.HandleFunc("POST /slots/release", func(w http.ResponseWriter, r *http.Request) {
		var req ReleaseRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if err := pool.Release(req.SlotID); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	return http.Serve(ln, mux)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}
