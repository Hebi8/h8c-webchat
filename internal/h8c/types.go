package h8c

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/h8c-webchat/internal/transcript"
)

var (
	// ErrSocketUnavailable indicates the hebi8XC control.sock is missing or refused connection.
	ErrSocketUnavailable = errors.New("h8c control socket unavailable")
	// ErrSessionPurged indicates the target session was forgotten/purged (HTTP 410 Gone).
	ErrSessionPurged = errors.New("h8c session purged")
)

// StatusResponse mirrors hebi8XC GET /v1/status top-level fields (with optional legacy nested node).
type StatusResponse struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Node *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"node,omitempty"`
	NodeID   string `json:"node_id,omitempty"`
	NodeName string `json:"node_name,omitempty"`
}

// WebArtifact mirrors hebi8XC sessions.WebArtifact.
type WebArtifact struct {
	ID      string `json:"id,omitempty"`
	Kind    string `json:"kind"`
	Title   string `json:"title,omitempty"`
	Content string `json:"content"`
}

// WebchatMessage mirrors hebi8XC sessions.WebchatMessage.
type WebchatMessage struct {
	ID        int64             `json:"id,omitempty"`
	Seq       int64             `json:"seq,omitempty"`
	TurnKey   string            `json:"turn_key,omitempty"`
	Role      string            `json:"role"`
	Text      string            `json:"text"`
	Thinking  string            `json:"thinking,omitempty"`
	Calls     []transcript.Call `json:"calls,omitempty"`
	Artifacts []WebArtifact     `json:"artifacts,omitempty"`
	Sidechain bool              `json:"sidechain,omitempty"`
	Model     string            `json:"model,omitempty"`
	Kind      string            `json:"kind,omitempty"`
	Time      int64             `json:"time,omitempty"`
}

// WebchatRequest mirrors hebi8XC sessions.WebchatRequest.
type WebchatRequest struct {
	NodeID      string           `json:"node_id,omitempty"`
	Mode        string           `json:"mode,omitempty"`
	Key         string           `json:"key"`
	Agent       string           `json:"agent,omitempty"`
	App         string           `json:"app,omitempty"`
	Title       string           `json:"title,omitempty"`
	Model       string           `json:"model,omitempty"`
	Project     string           `json:"project,omitempty"`
	ProjectPath string           `json:"project_path,omitempty"`
	Parent      string           `json:"parent,omitempty"`
	Spawned     *bool            `json:"spawned,omitempty"`
	CreatedAt   int64            `json:"created_at,omitempty"`
	UpdatedAt   int64            `json:"updated_at,omitempty"`
	Messages    []WebchatMessage `json:"messages"`
}

// WebchatResponse mirrors hebi8XC sessions.WebchatResponse.
type WebchatResponse struct {
	OK      bool   `json:"ok"`
	NodeID  string `json:"node_id"`
	Key     string `json:"key"`
	Rev     int64  `json:"rev"`
	Count   int    `json:"count"`
	Changed bool   `json:"changed"`
}

// HTTPError represents a non-2xx JSON/text response from control.sock.
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("h8c http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("h8c http %d", e.StatusCode)
}

// MapWebchatRequest converts a local session snapshot into a snapshot-mode h8c WebchatRequest.
func MapWebchatRequest(provider, convID, parentKey, title, model, project string, spawned bool, createdAtMs, updatedAtMs int64, msgs []transcript.Message) WebchatRequest {
	return MapWebchatRequestWithAccount(provider, convID, parentKey, title, model, project, "", spawned, createdAtMs, updatedAtMs, msgs)
}

// MapWebchatRequestWithAccount converts a local session snapshot into a snapshot-mode h8c WebchatRequest,
// mapping the clean scope to Project and the plain account_key to ProjectPath (matching hebi8-spine resolveH8CWebLens).
func MapWebchatRequestWithAccount(provider, convID, parentKey, title, model, project, accountKey string, spawned bool, createdAtMs, updatedAtMs int64, msgs []transcript.Message) WebchatRequest {
	req := WebchatRequest{
		Mode:        "snapshot",
		Key:         CanonicalWebchatKey(provider, convID),
		Agent:       canonicalAgent(provider),
		App:         provider,
		Title:       title,
		Model:       model,
		Project:     strings.TrimSpace(project),
		ProjectPath: strings.TrimSpace(accountKey),
		CreatedAt:   createdAtMs,
		UpdatedAt:   updatedAtMs,
		Messages:    make([]WebchatMessage, 0, len(msgs)),
	}
	if parentKey != "" {
		if p, c, ok := strings.Cut(parentKey, ":"); ok && c != "" {
			if pk := CanonicalWebchatKey(p, c); pk != req.Key {
				req.Parent = pk
			}
		}
	}
	if spawned || req.Parent != "" {
		t := true
		req.Spawned = &t
	}
	for i, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		turnKey := strings.TrimSpace(m.TurnKey)
		if turnKey == "" {
			turnKey = fmt.Sprintf("turn-%d", i+1)
		}
		arts := make([]WebArtifact, 0, len(m.Artifacts))
		for _, a := range m.Artifacts {
			kind := strings.TrimSpace(a.Kind)
			if kind == "" {
				kind = "artifact"
			}
			arts = append(arts, WebArtifact{Kind: kind, Title: a.Title, Content: a.Content})
		}
		msgKind := ""
		if m.IsApprovalEcho {
			msgKind = "meta"
		}
		req.Messages = append(req.Messages, WebchatMessage{
			Seq:       m.Seq,
			TurnKey:   turnKey,
			Role:      role,
			Text:      m.Text,
			Thinking:  m.Thinking,
			Calls:     m.Calls,
			Artifacts: arts,
			Sidechain: m.Sidechain != "",
			Model:     m.Model,
			Kind:      msgKind,
			Time:      m.CreatedAtMs,
		})
	}
	return req
}

// RawObject is a convenience alias for JSON payloads from control.sock.
type RawObject = json.RawMessage
