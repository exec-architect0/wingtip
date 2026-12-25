// Package llm implements the OpenAI-compatible streaming chat client used
// by wingtip: vision image parts, SSE streaming with instant context
// cancellation (barge-in), GBNF grammar injection for llama.cpp-family
// servers (top-level "grammar" field, verified against llama-server
// sources), and token accounting for the compaction trigger.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// ImageRef is a captured frame to send as a vision part (JPEG bytes).
type ImageRef struct {
	Data []byte // encoded image bytes (JPEG)
	Mime string // "image/jpeg" etc.
}

// DataURL renders the image as an OpenAI-compatible data URL.
func (r ImageRef) DataURL() string {
	mime := r.Mime
	if mime == "" {
		mime = "image/jpeg"
	}
	return "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(r.Data)
}

// Part is one content part of a message: text or an image.
type Part struct {
	Text  string
	Image *ImageRef
}

// Message is one chat message.
type Message struct {
	Role  string
	Parts []Part
}

// Sys builds a system message.
func Sys(text string) Message { return Message{Role: "system", Parts: []Part{{Text: text}}} }

// User builds a user message.
func User(parts ...Part) Message { return Message{Role: "user", Parts: parts} }

// UserText builds a text-only user message.
func UserText(text string) Message { return User(Part{Text: text}) }

// Assistant builds an assistant message.
func Assistant(text string) Message {
	return Message{Role: "assistant", Parts: []Part{{Text: text}}}
}

// Text joins the text parts of a message.
func (m Message) Text() string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Text != "" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// Usage reports token usage of one completion when the server provided it.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
}

// Request is one completion request.
type Request struct {
	Messages []Message
	// MaxTokens caps generation (0 = server default).
	MaxTokens int
	// Temperature (0 = unset).
	Temperature float64
	// Reasoning marks free-text requests (@T escalation, compaction):
	// grammar is not applied even on grammar-capable servers.
	Reasoning bool
}

// Response is the accumulated assistant text plus usage.
type Response struct {
	Text  string
	Usage Usage
}

// Client speaks the OpenAI-compatible /chat/completions API.
type Client struct {
	// BaseURL includes the versioned path prefix, e.g.
	// "https://api.openai.com/v1" or "http://127.0.0.1:8080/v1".
	BaseURL string
	APIKey  string
	Model   string
	// Grammar is the GBNF text sent as the top-level "grammar" field for
	// llama.cpp-compatible servers. Empty = cloud mode (no llama-isms:
	// no grammar, no cache_prompt, no stream_options).
	Grammar string

	// ContextWindow is the configured context size used for compaction
	// triggering (tokens); 0 disables.
	ContextWindow int

	HTTP *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{}
}

// wire types

type wirePart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type wireMessage struct {
	Role    string      `json:"role"`
	Content interface{} `json:"content"`
}

type wireRequest struct {
	Model         string        `json:"model"`
	Messages      []wireMessage `json:"messages"`
	Stream        bool          `json:"stream"`
	MaxTokens     int           `json:"max_tokens,omitempty"`
	Temperature   *float64      `json:"temperature,omitempty"`
	Grammar       string        `json:"grammar,omitempty"`
	CachePrompt   *bool         `json:"cache_prompt,omitempty"`
	StreamOptions *streamOpts   `json:"stream_options,omitempty"`
}

type streamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

func toWire(msgs []Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireMessage{Role: m.Role}
		if len(m.Parts) == 1 && m.Parts[0].Image == nil {
			wm.Content = m.Parts[0].Text // plain string form (best compatibility)
		} else {
			parts := make([]wirePart, 0, len(m.Parts))
			for _, p := range m.Parts {
				if p.Image != nil {
					parts = append(parts, wirePart{Type: "image_url", ImageURL: &imageURL{URL: p.Image.DataURL()}})
				}
				if p.Text != "" {
					parts = append(parts, wirePart{Type: "text", Text: p.Text})
				}
			}
			wm.Content = parts
		}
		out = append(out, wm)
	}
	return out
}

// llamaFamily reports whether llama-server-specific fields apply.
func (c *Client) llamaFamily(req Request) bool {
	return c.Grammar != "" && !req.Reasoning
}

// Complete streams one completion and returns the accumulated text.
// Cancelling ctx aborts the HTTP stream immediately (barge-in).
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	var temperature *float64
	if req.Temperature != 0 {
		temperature = &req.Temperature
	}
	wr := wireRequest{
		Model:       c.Model,
		Messages:    toWire(req.Messages),
		Stream:      true,
		MaxTokens:   req.MaxTokens,
		Temperature: temperature,
	}
	if c.llamaFamily(req) {
		wr.Grammar = c.Grammar
		t := true
		wr.CachePrompt = &t
		wr.StreamOptions = &streamOpts{IncludeUsage: true}
	}

	text, usage, err := c.doStream(ctx, wr)
	if err != nil && isStreamOptionsRejection(err) {
		// server didn't like stream_options: retry without it
		wr.StreamOptions = nil
		return c.plainRetry(ctx, wr)
	}
	return Response{Text: text, Usage: usage}, err
}

func (c *Client) plainRetry(ctx context.Context, wr wireRequest) (Response, error) {
	text, usage, err := c.doStream(ctx, wr)
	return Response{Text: text, Usage: usage}, err
}

func isStreamOptionsRejection(err error) bool {
	if se, ok := err.(StatusError); ok {
		return se.Code == 400 && strings.Contains(strings.ToLower(se.Body), "stream_options")
	}
	return false
}

// StatusError is a non-2xx completion response.
type StatusError struct {
	Code int
	Body string
}

func (e StatusError) Error() string {
	return fmt.Sprintf("model server returned %d: %s", e.Code, clamp(e.Body, 300))
}

func clamp(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func (c *Client) doStream(ctx context.Context, wr wireRequest) (string, Usage, error) {
	body, err := json.Marshal(wr)
	if err != nil {
		return "", Usage{}, err
	}
	hreq, err := http.NewRequestWithContext(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", Usage{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("User-Agent", "wingtip")
	if c.APIKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	resp, err := c.httpClient().Do(hreq)
	if err != nil {
		return "", Usage{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", Usage{}, StatusError{Code: resp.StatusCode, Body: string(b)}
	}

	var text strings.Builder
	var usage Usage
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if ctx.Err() != nil {
			return text.String(), usage, ctx.Err()
		}
		line := strings.TrimSpace(sc.Text())
		if line == "" || !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"usage"`
			XUsage *struct {
				PromptTokens     int `json:"prompt_tokens"`
				CompletionTokens int `json:"completion_tokens"`
			} `json:"x_usage"` // llama-server reports usage under x_usage when requested
		}
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // tolerate keep-alives and unexpected lines
		}
		if len(chunk.Choices) > 0 {
			text.WriteString(chunk.Choices[0].Delta.Content)
		}
		if chunk.Usage != nil {
			usage.PromptTokens = chunk.Usage.PromptTokens
			usage.CompletionTokens = chunk.Usage.CompletionTokens
		}
		if chunk.XUsage != nil {
			usage.PromptTokens = chunk.XUsage.PromptTokens
			usage.CompletionTokens = chunk.XUsage.CompletionTokens
		}
	}
	if err := sc.Err(); err != nil && ctx.Err() == nil {
		return text.String(), usage, err
	}
	if ctx.Err() != nil {
		return text.String(), usage, ctx.Err()
	}
	return text.String(), usage, nil
}

// EstimateTokens approximates the token footprint of a transcript for
// compaction triggering (chars/4 + 1.2k per image). Servers that report
// real usage override this.
func EstimateTokens(msgs []Message) int {
	t := 0
	for _, m := range msgs {
		t += len(m.Text())/4 + 4
		for _, p := range m.Parts {
			if p.Image != nil {
				t += 1200
			}
		}
	}
	return t
}
