package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

// Protocol is the MCP revision the bridge speaks: stateless, one POST is one tool call.
const Protocol = "2026-07-28"

// ToolError is a tool's refusal, in the relay's words (isError: true). It is not retried.
type ToolError struct {
	Tool string
	Text string
}

func (e *ToolError) Error() string { return "anypush " + e.Tool + ": " + e.Text }

// RetryError is a failure worth trying again, after Wait when the server said how long.
type RetryError struct {
	Err  error
	Wait time.Duration
}

func (e *RetryError) Error() string { return e.Err.Error() }
func (e *RetryError) Unwrap() error { return e.Err }

var rpcID atomic.Int64

// Call runs one tool and decodes its structured result into out (may be nil).
func (c *Client) Call(ctx context.Context, tool string, args any, out any) error {
	for attempt := 0; ; attempt++ {
		tok, err := c.token(ctx)
		if err != nil {
			return err
		}
		status, res, retryAfter, err := c.post(ctx, tok, tool, args)
		if err != nil {
			return &RetryError{Err: err}
		}
		switch {
		case status == http.StatusUnauthorized && attempt == 0:
			// The access token was refused: refresh once and try again.
			if err := c.Refresh(ctx, c.Grant().RefreshToken); err != nil {
				return err
			}
			continue
		case status == http.StatusUnauthorized:
			// A fresh token refused right after a refresh the server accepted: not a lost grant (only the token
			// endpoint can say that). Try again later and keep the refresh token.
			return &RetryError{Err: fmt.Errorf("anypush %s: a new access token was refused (HTTP 401)", tool), Wait: 30 * time.Second}
		case status == http.StatusTooManyRequests || status >= 500:
			return &RetryError{Err: fmt.Errorf("anypush %s: HTTP %d", tool, status), Wait: retryAfter}
		case status != http.StatusOK:
			return &ToolError{Tool: tool, Text: fmt.Sprintf("HTTP %d", status)}
		}
		return decodeResult(tool, res, out)
	}
}

type rpcAnswer struct {
	Result *struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent json.RawMessage `json:"structuredContent"`
		IsError           bool            `json:"isError"`
	} `json:"result"`
	Error *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func decodeResult(tool string, raw []byte, out any) error {
	var a rpcAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return &RetryError{Err: fmt.Errorf("anypush %s: unreadable answer", tool)}
	}
	if a.Error != nil {
		return &ToolError{Tool: tool, Text: a.Error.Message}
	}
	if a.Result == nil {
		return &RetryError{Err: fmt.Errorf("anypush %s: empty answer", tool)}
	}
	text := ""
	for _, b := range a.Result.Content {
		if b.Type == "text" {
			text = b.Text
			break
		}
	}
	if a.Result.IsError {
		if isPassing(text) {
			return &RetryError{Err: &ToolError{Tool: tool, Text: text}, Wait: secondsIn(text)}
		}
		return &ToolError{Tool: tool, Text: text}
	}
	if out == nil {
		return nil
	}
	body := a.Result.StructuredContent
	if len(body) == 0 || string(body) == "null" {
		body = []byte(text)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("anypush %s: the result does not decode: %w", tool, err)
	}
	return nil
}

// isPassing says whether a tool's refusal is about time (rate limits, a busy relay) rather than the request.
func isPassing(text string) bool {
	for _, p := range []string{"Try again in", "Try again", "could not do this now"} {
		if bytes.Contains([]byte(text), []byte(p)) {
			return true
		}
	}
	return false
}

// secondsIn reads "Try again in N seconds".
func secondsIn(text string) time.Duration {
	i := bytes.Index([]byte(text), []byte("Try again in "))
	if i < 0 {
		return 0
	}
	rest := text[i+len("Try again in "):]
	n := 0
	for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
		n++
	}
	s, err := strconv.Atoi(rest[:n])
	if err != nil {
		return 0
	}
	return time.Duration(s) * time.Second
}

func (c *Client) post(ctx context.Context, token, tool string, args any) (int, []byte, time.Duration, error) {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": rpcID.Add(1), "method": "tools/call",
		"params": map[string]any{
			"name": tool, "arguments": args,
			"_meta": map[string]any{
				"io.modelcontextprotocol/protocolVersion":    Protocol,
				"io.modelcontextprotocol/clientCapabilities": map[string]any{},
			},
		},
	})
	if err != nil {
		return 0, nil, 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.MCPURL, bytes.NewReader(payload))
	if err != nil {
		return 0, nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", Protocol)
	req.Header.Set("Mcp-Method", "tools/call")
	req.Header.Set("Mcp-Name", tool)
	req.Header.Set("User-Agent", c.UserAgent)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, 0, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, nil, 0, err
	}
	var wait time.Duration
	if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
		wait = time.Duration(s) * time.Second
	}
	if ct := res.Header.Get("Content-Type"); len(ct) >= 17 && ct[:17] == "text/event-stream" {
		raw = lastEvent(raw)
	}
	return res.StatusCode, raw, wait, nil
}

// lastEvent takes the JSON of the last data line of a server-sent event stream.
func lastEvent(raw []byte) []byte {
	var last []byte
	for _, line := range bytes.Split(raw, []byte("\n")) {
		if bytes.HasPrefix(line, []byte("data:")) {
			last = bytes.TrimSpace(line[5:])
		}
	}
	if last == nil {
		return raw
	}
	return last
}

// Ask is the ask tool's input.
type Ask struct {
	Question       string   `json:"question"`
	Title          string   `json:"title,omitempty"`
	Choices        []string `json:"choices,omitempty"`
	Reply          bool     `json:"reply,omitempty"`
	Expires        string   `json:"expires,omitempty"`
	Sensitive      bool     `json:"sensitive,omitempty"`
	Image          string   `json:"image,omitempty"`
	Ring           bool     `json:"ring,omitempty"`
	WaitSeconds    *int     `json:"wait_seconds,omitempty"`
	IdempotencyKey string   `json:"idempotency_key,omitempty"`
}

// Answer is an ask as ask, get_answer and cancel_ask return it.
type Answer struct {
	ID              int64   `json:"id"`
	Status          string  `json:"status"` // waiting, answered, expired, cancelled
	Answer          *string `json:"answer"`
	AnsweredVia     *string `json:"answered_via"`
	AnsweredAt      *string `json:"answered_at"`
	AnsweredBy      string  `json:"answered_by"`
	TimedOut        bool    `json:"timed_out"`
	PriorityLowered bool    `json:"priority_lowered"`
	RingLowered     bool    `json:"ring_lowered"`
}

// Text is the answer, empty when there is none.
func (a Answer) Text() string {
	if a.Answer == nil {
		return ""
	}
	return *a.Answer
}

// Notify is the notify tool's input.
type Notify struct {
	Message        string `json:"message"`
	Title          string `json:"title,omitempty"`
	Priority       string `json:"priority,omitempty"`
	Link           string `json:"link,omitempty"`
	Image          string `json:"image,omitempty"`
	Ring           bool   `json:"ring,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Sent is notify's result.
type Sent struct {
	ID              int64 `json:"id"`
	PriorityLowered bool  `json:"priority_lowered"`
	RingLowered     bool  `json:"ring_lowered"`
}

// Features the server offers beyond the base tools.
type Features struct {
	IdempotencyKey bool
}

// SendAsk asks a question. Without server support for idempotency keys the key is left out.
func (c *Client) SendAsk(ctx context.Context, a Ask, f Features) (Answer, error) {
	if !f.IdempotencyKey {
		a.IdempotencyKey = ""
	}
	zero := 0
	if a.WaitSeconds == nil {
		a.WaitSeconds = &zero
	}
	var out Answer
	err := c.Call(ctx, "ask", a, &out)
	return out, err
}

// GetAnswer reads an answer, waiting up to wait.
func (c *Client) GetAnswer(ctx context.Context, id int64, wait time.Duration) (Answer, error) {
	var out Answer
	err := c.Call(ctx, "get_answer", map[string]any{"id": id, "wait_seconds": int(wait / time.Second)}, &out)
	return out, err
}

// CancelAsk takes a question back. A question that is no longer waiting is not an error.
func (c *Client) CancelAsk(ctx context.Context, id int64) (Answer, error) {
	var out Answer
	err := c.Call(ctx, "cancel_ask", map[string]any{"id": id}, &out)
	return out, err
}

// SendNotify sends a message.
func (c *Client) SendNotify(ctx context.Context, n Notify, f Features) (Sent, error) {
	if !f.IdempotencyKey {
		n.IdempotencyKey = ""
	}
	var out Sent
	err := c.Call(ctx, "notify", n, &out)
	return out, err
}

// Upload is upload_image's result.
type Upload struct {
	UploadURL string `json:"upload_url"`
	Image     string `json:"image"`
}

// UploadImage puts a picture where the next ask or notify can name it.
func (c *Client) UploadImage(ctx context.Context, data []byte, contentType string) (string, error) {
	var up Upload
	if err := c.Call(ctx, "upload_image", map[string]any{}, &up); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, up.UploadURL, bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", c.UserAgent)
	res, err := c.short().Do(req)
	if err != nil {
		return "", &RetryError{Err: err}
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode/100 != 2 {
		return "", fmt.Errorf("anypush: the picture upload answered HTTP %d", res.StatusCode)
	}
	return up.Image, nil
}

// ListTools reads the tool listing; the bridge uses it to learn whether ask takes an idempotency key.
func (c *Client) ListTools(ctx context.Context) (Features, error) {
	tok, err := c.token(ctx)
	if err != nil {
		return Features{}, err
	}
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": rpcID.Add(1), "method": "tools/list",
		"params": map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    Protocol,
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.MCPURL, bytes.NewReader(payload))
	if err != nil {
		return Features{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("MCP-Protocol-Version", Protocol)
	req.Header.Set("Mcp-Method", "tools/list")
	req.Header.Set("User-Agent", c.UserAgent)
	res, err := c.short().Do(req)
	if err != nil {
		return Features{}, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != http.StatusOK {
		return Features{}, fmt.Errorf("anypush tools/list: HTTP %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); len(ct) >= 17 && ct[:17] == "text/event-stream" {
		raw = lastEvent(raw)
	}
	var a struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return Features{}, errors.New("anypush tools/list: unreadable answer")
	}
	var f Features
	for _, t := range a.Result.Tools {
		if t.Name == "ask" {
			_, f.IdempotencyKey = t.InputSchema.Properties["idempotency_key"]
		}
	}
	return f, nil
}
