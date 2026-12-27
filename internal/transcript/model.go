package transcript

import (
	"fmt"
	"strings"
	"unicode"
)

// Conversation is the sanitized archive wire payload sent from the extension to h8c-webchat.
// Browser cookies, session tokens, and site headers never enter this package.
type Conversation struct {
	Provider        string    `json:"provider"`
	ConvID          string    `json:"conv_id"`
	AccountKey      string    `json:"account_key"`
	ParentKey       string    `json:"parent_key,omitempty"`
	ParentConfirmed bool      `json:"parent_confirmed,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	Status          string    `json:"status,omitempty"`
	Title           string    `json:"title,omitempty"`
	Model           string    `json:"model,omitempty"`
	CreatedAtMs     int64     `json:"created_at_ms,omitempty"`
	UpdatedAtMs     int64     `json:"updated_at_ms,omitempty"`
	Messages        []Message `json:"messages"`
	ChildIDs        []string  `json:"children,omitempty"`
}

type Message struct {
	ID             int64      `json:"id,omitempty"`
	TurnKey        string     `json:"turn_key"`
	Seq            int64      `json:"seq"`
	Role           string     `json:"role"`
	IsApprovalEcho bool       `json:"is_approval_echo,omitempty"`
	Text           string     `json:"text"`
	Thinking       string     `json:"thinking,omitempty"`
	Calls          []Call     `json:"calls"`
	Artifacts      []Artifact `json:"artifacts"`
	Model          string     `json:"model,omitempty"`
	CreatedAtMs    int64      `json:"created_at_ms,omitempty"`
	Sidechain      string     `json:"sidechain,omitempty"`
}

// Call aligns 1:1 with hebi8XC sessions.Call so raw archives stay portable.
type Call struct {
	Call      string `json:"call"`
	Tool      string `json:"tool"`
	Input     string `json:"input,omitempty"`
	Output    string `json:"output,omitempty"`
	Error     bool   `json:"error,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
	Files     []File `json:"files,omitempty"`
}

type File struct {
	Path string `json:"path"`
	Op   string `json:"op"`
}

type Artifact struct {
	Kind    string `json:"kind"`
	Title   string `json:"title,omitempty"`
	Content string `json:"content"`
}

func IsProvider(p string) bool {
	return p == "gemini" || p == "chatgpt" || p == "claude"
}

// ValidateIdentifier rejects path traversal, wildcards, and control characters on external IDs.
func ValidateIdentifier(id string) error {
	if id == "" || id == "*" || id == "." || id == ".." || strings.TrimSpace(id) != id ||
		strings.ContainsAny(id, `/\`) || strings.ContainsFunc(id, unicode.IsControl) {
		return fmt.Errorf("invalid identifier %q", id)
	}
	return nil
}

func (c Conversation) SessionKey() string {
	return c.Provider + ":" + c.ConvID
}

func (c *Conversation) Normalize() error {
	if !IsProvider(c.Provider) {
		return fmt.Errorf("unsupported provider %q", c.Provider)
	}
	if err := ValidateIdentifier(c.ConvID); err != nil {
		return fmt.Errorf("conv_id: %w", err)
	}
	if err := ValidateIdentifier(c.AccountKey); err != nil {
		return fmt.Errorf("account_key: %w", err)
	}

	var parentConvID string
	if c.ParentKey != "" {
		prefix := c.Provider + ":"
		if !strings.HasPrefix(c.ParentKey, prefix) {
			return fmt.Errorf("parent_key %q must belong to provider %q", c.ParentKey, c.Provider)
		}
		parentConvID = strings.TrimPrefix(c.ParentKey, prefix)
		if err := ValidateIdentifier(parentConvID); err != nil {
			return fmt.Errorf("parent_key: %w", err)
		}
		if parentConvID == c.ConvID {
			return fmt.Errorf("self-referential parent_key %q", c.ParentKey)
		}
	}

	if c.Kind == "" {
		if c.ParentKey != "" {
			c.Kind = "subagent"
		} else {
			c.Kind = "chat"
		}
	}
	switch c.Kind {
	case "chat", "task", "scheduled", "subagent":
	default:
		return fmt.Errorf("unsupported session kind %q", c.Kind)
	}

	seenTurns := make(map[string]bool, len(c.Messages))
	var nextSeq int64 = 1
	var minTime, maxTime int64
	for i := range c.Messages {
		m := &c.Messages[i]
		switch m.Role {
		case "user", "assistant", "system", "tool":
		default:
			return fmt.Errorf("message[%d]: invalid role %q", i, m.Role)
		}
		m.TurnKey = strings.TrimSpace(m.TurnKey)
		if m.TurnKey == "" {
			m.TurnKey = fmt.Sprintf("turn-%d", i+1)
		}
		if seenTurns[m.TurnKey] {
			return fmt.Errorf("duplicate turn_key %q", m.TurnKey)
		}
		seenTurns[m.TurnKey] = true
		if m.Seq < nextSeq {
			m.Seq = nextSeq
		}
		nextSeq = m.Seq + 1
		if m.Calls == nil {
			m.Calls = []Call{}
		}
		if m.Artifacts == nil {
			m.Artifacts = []Artifact{}
		}
		if m.CreatedAtMs > 0 {
			if minTime == 0 || m.CreatedAtMs < minTime {
				minTime = m.CreatedAtMs
			}
			if m.CreatedAtMs > maxTime {
				maxTime = m.CreatedAtMs
			}
		}
	}
	if c.CreatedAtMs == 0 {
		c.CreatedAtMs = minTime
	}
	if c.UpdatedAtMs == 0 {
		c.UpdatedAtMs = maxTime
	}
	if c.CreatedAtMs == 0 && c.UpdatedAtMs > 0 {
		c.CreatedAtMs = c.UpdatedAtMs
	}

	if len(c.ChildIDs) > 0 {
		seenChild := make(map[string]bool, len(c.ChildIDs))
		clean := make([]string, 0, len(c.ChildIDs))
		for _, id := range c.ChildIDs {
			if id == c.ConvID || id == parentConvID {
				continue
			}
			if ValidateIdentifier(id) != nil || seenChild[id] {
				continue
			}
			seenChild[id] = true
			clean = append(clean, id)
		}
		c.ChildIDs = clean
	}
	return nil
}
