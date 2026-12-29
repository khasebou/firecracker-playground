// Guest-side echo server. Runs inside the microVM, stdlib only.
package main

import (
	"io"
	"log"
	"net/http"
	"os"
	"strings"
)

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(body) == 0 {
			body = []byte(r.URL.Query().Get("msg"))
		}
		w.Write(body)
	})

	if uptime, err := os.ReadFile("/proc/uptime"); err == nil {
		log.Printf("echo: kernel uptime at listen = %ss", strings.Fields(string(uptime))[0])
	}
	log.Println("echo server listening on :8080")
	if err := http.ListenAndServe(":8080", mux); err != nil {
		log.Fatal(err)
	}
}
