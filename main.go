package main

import (
	"log"
	"log/slog"
	"os"
	"runtime"

	"github.com/sharat87/httpbun/server"
	"github.com/sharat87/httpbun/server/spec"
)

func main() {
	c := spec.ParseArgs()
	if logger := server.NewLogger(c, os.Stderr); logger != nil {
		// The log package's lines go through it too, so every line is JSON.
		slog.SetDefault(logger)
	}
	log.Printf("Starting with %+v", c)

	log.Printf("OS: %q, Arch: %q.", runtime.GOOS, runtime.GOARCH)
	log.Printf("Commit: %q, Built: %q.", c.Commit, c.Date)

	s := server.StartNew(c)
	log.Printf("Serving on %v", s.Addr)
	log.Fatal(s.Wait())
}
