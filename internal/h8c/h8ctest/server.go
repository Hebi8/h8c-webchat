package h8ctest

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

// StartServer starts a mock h8c HTTP server over a short Unix domain socket path
// and registers cleanup on tb.
func StartServer(tb testing.TB, handler http.Handler) string {
	tb.Helper()
	// Short temp dir keeps Unix socket path < 104 bytes on macOS/Linux.
	dir, err := os.MkdirTemp("", "h8c-*")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		tb.Fatal(err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	tb.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}
