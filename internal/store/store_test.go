package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

func TestFourTierRoutingAccountSwitchAndWatermark(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "webchat.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Discovered account carrying override must be rejected cleanly.
	if _, err := db.UpsertAccount(Account{Provider: "gemini", AccountKey: "u1", Scope: "repo:x", Discovered: true}); err == nil {
		t.Fatal("expected discovered account with override to fail validation")
	}

	_, changed1, err := db.UpsertAccountChanged(Account{Provider: "gemini", AccountKey: "u1", Label: "Main", Discovered: true})
	if err != nil || !changed1 {
		t.Fatalf("discover u1: changed=%v err=%v", changed1, err)
	}

	// Hold an IMMEDIATE writer lock on a second connection and verify that an identical discovery heartbeat
	// succeeds immediately via a WAL read-only check without hitting SQLITE_BUSY!
	writerHold, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open writerHold: %v", err)
	}
	defer writerHold.Close()
	holdTx, err := writerHold.db.Begin()
	if err != nil {
		t.Fatalf("begin holdTx: %v", err)
	}
	_, changed2, err := db.UpsertAccountChanged(Account{Provider: "gemini", AccountKey: "u1", Label: "Main", Discovered: true})
	_ = holdTx.Rollback()
	if err != nil || changed2 {
		t.Fatalf("expected repeated discovery heartbeat under active writer to succeed without SQLITE_BUSY, changed=%v err=%v", changed2, err)
	}

	for _, acct := range []Account{
		{Provider: "*", AccountKey: "*", Scope: "workspace:general", InjectMode: "auto", CompilePolicy: "compile"},
		{Provider: "*", AccountKey: "u1", Domain: "life", InjectMode: "off", CompilePolicy: "compile"},
		{Provider: "gemini", AccountKey: "*", Scope: "repo:Hebi8/hebi8-spine", Domain: "work", CompilePolicy: "archive_only"},
		{Provider: "gemini", AccountKey: "priv", CompilePolicy: "archive_only"},
	} {
		if _, err := db.UpsertAccount(acct); err != nil {
			t.Fatalf("UpsertAccount(%s,%s): %v", acct.Provider, acct.AccountKey, err)
		}
	}

	_, changedExplicit, err := db.UpsertAccountChanged(Account{Provider: "gemini", AccountKey: "priv", CompilePolicy: "archive_only"})
	if err != nil || changedExplicit {
		t.Fatalf("expected identical explicit route upsert to be no-op, changed=%v err=%v", changedExplicit, err)
	}

	r, err := db.ResolveRoute("gemini", "u1")
	if err != nil || r.Scope != "repo:Hebi8/hebi8-spine" || r.CompilePolicy != "archive_only" || r.Label != "Main" {
		t.Fatalf("route = %+v, err=%v", r, err)
	}

	conv := transcript.Conversation{
		Provider:    "gemini",
		ConvID:      "c_task000000000001",
		AccountKey:  "work",
		Kind:        "task",
		Status:      "running",
		Title:       "H8C capture sync",
		UpdatedAtMs: 1000,
		Messages: []transcript.Message{
			{TurnKey: "1:u", Role: "user", Text: "检查双路审查与记忆投影"},
			{TurnKey: "1:a", Role: "assistant", Text: "已启动子代理", Thinking: "核对 RPC 槽位"},
		},
	}
	rev1, err := db.UpsertSession(conv)
	if err != nil || rev1 != 1 {
		t.Fatalf("UpsertSession rev1=%d err=%v", rev1, err)
	}

	// Timestamp-only touch must advance updated_at_ms so subsequent stale edits are rejected.
	conv.UpdatedAtMs = 3000
	if _, err := db.UpsertSession(conv); err != nil {
		t.Fatalf("timestamp refresh: %v", err)
	}
	stale := conv
	stale.UpdatedAtMs = 2000
	stale.Messages = []transcript.Message{{TurnKey: "1:u", Role: "user", Text: "stale overwrite"}}
	if _, err := db.UpsertSession(stale); err != nil {
		t.Fatalf("stale upsert: %v", err)
	}
	got, err := db.GetMessages("gemini:c_task000000000001")
	if err != nil || got[0].Text == "stale overwrite" {
		t.Fatalf("stale edit overwrote newer watermark: %+v", got)
	}

	// Zero-timestamp stale overwrite with fewer messages must also be rejected.
	zeroStale := conv
	zeroStale.UpdatedAtMs = 0
	zeroStale.Messages = []transcript.Message{{TurnKey: "1:u", Role: "user", Text: "zero stale"}}
	if _, err := db.UpsertSession(zeroStale); err != nil {
		t.Fatalf("zero-timestamp stale upsert: %v", err)
	}
	gotZero, err := db.GetMessages("gemini:c_task000000000001")
	if err != nil || len(gotZero) != 2 || gotZero[0].Text == "zero stale" {
		t.Fatalf("zero-timestamp stale edit overwrote newer session: %+v", gotZero)
	}

	// Switching an identical transcript to an archive_only account must re-route and advance rev.
	conv.AccountKey = "priv"
	conv.UpdatedAtMs = 3500
	rev2, err := db.UpsertSession(conv)
	if err != nil || rev2 <= rev1 {
		t.Fatalf("account switch rev2=%d (rev1=%d) err=%v", rev2, rev1, err)
	}
	sess, err := db.GetSession("gemini:c_task000000000001")
	if err != nil || sess.AccountKey != "priv" || sess.CompilePolicy != "archive_only" {
		t.Fatalf("switched session = %+v, err=%v", sess, err)
	}

	if err := db.DeleteAccount("*", "*"); err == nil {
		t.Fatal("expected deleting (*,*) global route to fail")
	}
	if err := db.DeleteAccount("gemini", "priv"); err != nil {
		t.Fatalf("DeleteAccount(gemini, priv): %v", err)
	}
	sessAfterDel, err := db.GetSession("gemini:c_task000000000001")
	if err != nil || sessAfterDel.ScopeHint != "repo:Hebi8/hebi8-spine" {
		t.Fatalf("rerouted session after DeleteAccount = %+v, err=%v", sessAfterDel, err)
	}

	// Verify ListRunningSessions stays bounded at 100.
	for i := 0; i < 105; i++ {
		if _, err := db.UpsertSession(transcript.Conversation{
			Provider:    "gemini",
			ConvID:      fmt.Sprintf("c_run_%04d", i),
			AccountKey:  "work",
			Kind:        "task",
			Status:      "running",
			UpdatedAtMs: int64(4000 + i),
			Messages:    []transcript.Message{{TurnKey: "1", Role: "user", Text: "run"}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	polledRunning, err := db.ListRunningSessions()
	if err != nil || len(polledRunning) != 100 {
		t.Fatalf("len(ListRunningSessions) = %d, err=%v", len(polledRunning), err)
	}
}

func TestSubsessionRequeueParentCycleAndSearch(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "webchat.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// 1. Multi-hop parent cycle must be rejected.
	_, err = db.UpsertSession(transcript.Conversation{
		Provider:        "gemini",
		ConvID:          "c_a",
		AccountKey:      "u0",
		ParentKey:       "gemini:c_b",
		ParentConfirmed: true,
		Kind:            "subagent",
		Messages:        []transcript.Message{{TurnKey: "1", Role: "user", Text: "a"}},
	})
	if err != nil {
		t.Fatalf("insert c_a: %v", err)
	}
	_, err = db.UpsertSession(transcript.Conversation{
		Provider:        "gemini",
		ConvID:          "c_b",
		AccountKey:      "u0",
		ParentKey:       "gemini:c_a",
		ParentConfirmed: true,
		Kind:            "subagent",
		Messages:        []transcript.Message{{TurnKey: "1", Role: "user", Text: "b"}},
	})
	if err == nil {
		t.Fatal("expected cyclic parent_key chain gemini:c_a <-> gemini:c_b to fail")
	}

	// 2. Top-level session cannot be accidentally reparented by unconfirmed backfill hint.
	_, err = db.UpsertSession(transcript.Conversation{
		Provider:    "gemini",
		ConvID:      "c_top0000000000001",
		AccountKey:  "u0",
		Kind:        "chat",
		Title:       "独立主对话",
		UpdatedAtMs: 1000,
		Messages:    []transcript.Message{{TurnKey: "1", Role: "user", Text: "你好"}},
	})
	if err != nil {
		t.Fatalf("seed top-level: %v", err)
	}
	_, err = db.UpsertSession(transcript.Conversation{
		Provider:        "gemini",
		ConvID:          "c_top0000000000001",
		AccountKey:      "u0",
		ParentKey:       "gemini:c_other00000000001",
		ParentConfirmed: false,
		Kind:            "subagent",
		UpdatedAtMs:     2000,
		Messages:        []transcript.Message{{TurnKey: "1", Role: "user", Text: "你好"}},
	})
	if err == nil {
		t.Fatal("expected unconfirmed reparent of top-level session to fail")
	}

	// 3. Running child re-enqueues until completed + escaped wildcard search.
	_, err = db.UpsertSession(transcript.Conversation{
		Provider:    "gemini",
		ConvID:      "c_parent0000000001",
		AccountKey:  "u0",
		Kind:        "task",
		Status:      "running",
		UpdatedAtMs: 1000,
		Messages:    []transcript.Message{{TurnKey: "1", Role: "user", Text: "Run audit"}},
		ChildIDs:    []string{"c_child00000000001"},
	})
	if err != nil {
		t.Fatalf("upsert parent: %v", err)
	}
	if n, err := db.CountPendingChildren(); err != nil || n != 1 {
		t.Fatalf("CountPendingChildren = %d, err=%v", n, err)
	}
	_, _ = db.UpsertSession(transcript.Conversation{
		Provider:        "gemini",
		ConvID:          "c_child00000000001",
		AccountKey:      "u0",
		ParentKey:       "gemini:c_parent0000000001",
		ParentConfirmed: true,
		Kind:            "subagent",
		Status:          "running",
		UpdatedAtMs:     1200,
		Messages:        []transcript.Message{{TurnKey: "1", Role: "assistant", Text: "partial", Thinking: "trigramFullTextKeyword"}},
	})
	_ = db.UpdateChildState("gemini", "c_child00000000001", "done")

	_, _ = db.UpsertSession(transcript.Conversation{
		Provider:    "gemini",
		ConvID:      "c_parent0000000001",
		AccountKey:  "u0",
		Kind:        "task",
		Status:      "completed",
		UpdatedAtMs: 2000,
		Messages:    []transcript.Message{{TurnKey: "1", Role: "user", Text: "Run audit"}, {TurnKey: "2", Role: "assistant", Text: "All done 记忆归档"}},
		ChildIDs:    []string{"c_child00000000001"},
	})
	if n, err := db.CountPendingChildren(); err != nil || n != 1 {
		t.Fatalf("expected running child re-queued, count=%d err=%v", n, err)
	}

	hitsShort, err := db.ListSessions(SessionFilter{Query: "记忆"})
	if err != nil || len(hitsShort) != 1 || hitsShort[0].ConvID != "c_parent0000000001" {
		t.Fatalf("short CJK search hits = %+v, err=%v", hitsShort, err)
	}
	hitsFTS, err := db.ListSessions(SessionFilter{Query: "trigramFullText"})
	if err != nil || len(hitsFTS) != 1 || hitsFTS[0].ConvID != "c_child00000000001" {
		t.Fatalf("FTS5 thinking search hits = %+v, err=%v", hitsFTS, err)
	}
}
