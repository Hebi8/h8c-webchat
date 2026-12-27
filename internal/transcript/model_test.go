package transcript

import "testing"

func TestNormalizeConversationAndCycleFiltering(t *testing.T) {
	c := Conversation{
		Provider:   "gemini",
		ConvID:     "c_parent1234567890",
		AccountKey: "work@example.com",
		Kind:       "task",
		Messages: []Message{
			{TurnKey: "t1:user", Role: "user", Text: "Plan H8C capture slice", CreatedAtMs: 1000},
			{TurnKey: "t1:assistant", Role: "assistant", Text: "Done", Thinking: "Checking", CreatedAtMs: 2500},
		},
		ChildIDs: []string{"c_parent1234567890", "c_child00000000001", "c_child00000000001", "../bad"},
	}
	if err := c.Normalize(); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if c.CreatedAtMs != 1000 || c.UpdatedAtMs != 2500 {
		t.Fatalf("timestamps = (%d, %d), want (1000, 2500)", c.CreatedAtMs, c.UpdatedAtMs)
	}
	if c.Messages[0].Seq != 1 || c.Messages[1].Seq != 2 {
		t.Fatalf("seqs = (%d, %d), want (1, 2)", c.Messages[0].Seq, c.Messages[1].Seq)
	}
	if len(c.ChildIDs) != 1 || c.ChildIDs[0] != "c_child00000000001" {
		t.Fatalf("ChildIDs = %v, want [c_child00000000001]", c.ChildIDs)
	}

	bad := Conversation{Provider: "gemini", ConvID: "../escape", AccountKey: "u0"}
	if err := bad.Normalize(); err == nil {
		t.Fatal("expected traversal conv_id rejection")
	}
}
