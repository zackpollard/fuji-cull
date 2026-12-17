package main

import (
	"log"
	"net/http"
	_ "net/http/pprof" // registers on http.DefaultServeMux, which only this serves
	"os"
)

// startProfiler serves Go's profiler when FUJI_PPROF names an address, e.g.
// FUJI_PPROF=127.0.0.1:6060 — how the app's idle CPU and its memory were
// measured. Off unless asked for, and on its own listener: the engine's port
// serves its own mux, never DefaultServeMux, so nothing leaks onto it.
func startProfiler() {
	addr := os.Getenv("FUJI_PPROF")
	if addr == "" {
		return
	}
	go func() { log.Printf("pprof: %v", http.ListenAndServe(addr, nil)) }()
	log.Printf("pprof: http://%s/debug/pprof/", addr)
}
