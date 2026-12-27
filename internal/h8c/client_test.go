package h8c

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func startFakeH8C(t *testing.T, h http.Handler) string {
	t.Helper()
	// Short temp dir keeps Unix socket path < 104 bytes on macOS/Linux.
	dir, err := os.MkdirTemp("", "h8c-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})
	return sock
}

func TestClientEndpointsAndErrors(t *testing.T) {
	ctx := context.Background()
	missingDir, err := os.MkdirTemp("", "h8c-m-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(missingDir) })
	missing := NewClient(filepath.Join(missingDir, "missing.sock"))
	if _, err := missing.Status(ctx); !errors.Is(err, ErrSocketUnavailable) {
		t.Fatalf("expected ErrSocketUnavailable, got %v", err)
	}
	if missing.Ping(ctx) {
		t.Fatal("expected Ping=false on missing socket")
	}

	var gotForget string
	var gotIngest WebchatRequest
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"node_id":"n1"}`))
	})
	mux.HandleFunc("POST /v1/sessions/forget", func(w http.ResponseWriter, r *http.Request) {
		gotForget = r.URL.RawQuery
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("POST /v1/sessions/webchat", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotIngest); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if gotIngest.Key == "webchat:gemini:purged1" {
			http.Error(w, "session was forgotten", http.StatusGone)
			return
		}
		_ = json.NewEncoder(w).Encode(WebchatResponse{OK: true, NodeID: "n1", Key: gotIngest.Key, Rev: 7, Count: len(gotIngest.Messages), Changed: true})
	})

	c := NewClient(startFakeH8C(t, mux))
	if !c.Ping(ctx) {
		t.Fatal("expected Ping=true on active fake h8c socket")
	}
	if _, err := c.Status(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Forget(ctx, "n1", "webchat:gemini:c1"); err != nil {
		t.Fatal(err)
	}
	if gotForget != "key=webchat%3Agemini%3Ac1&node=n1" {
		t.Fatalf("unexpected forget query: %s", gotForget)
	}

	req := MapWebchatRequest("gemini", "conv 1..2", "gemini:parent1", "Title", "gemini-2.5", "proj", false, 1000, 2000, []transcript.Message{
		{TurnKey: "t1", Seq: 1, Role: "user", Text: "hi", CreatedAtMs: 1000},
	})
	resp, err := c.IngestWebchat(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if !resp.OK || resp.Rev != 7 || gotIngest.Key != "webchat:gemini:conv_201_2e_2e2" || gotIngest.Parent != "webchat:gemini:parent1" || gotIngest.Spawned == nil || !*gotIngest.Spawned {
		t.Fatalf("unexpected ingest result=%+v req=%+v", resp, gotIngest)
	}
	if FormatWebchatKey("gemini", "a b") == FormatWebchatKey("gemini", "a_b") {
		t.Fatalf("key collision between space and underscore")
	}

	if _, err := c.IngestWebchat(ctx, WebchatRequest{Key: "webchat:gemini:purged1"}); !errors.Is(err, ErrSessionPurged) {
		t.Fatalf("expected ErrSessionPurged on 410, got %v", err)
	}

	acctReq := MapWebchatRequestWithAccount("gemini", "c1", "", "Title", "gemini-2.5", "workspace:general", "gemini:2b6d", false, 1000, 2000, nil)
	if acctReq.Project != "workspace:general" || acctReq.ProjectPath != "gemini:2b6d" {
		t.Fatalf("expected clean scope and plain account_key, got project=%q project_path=%q", acctReq.Project, acctReq.ProjectPath)
	}
}
