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
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
	// "http://127.0.0.1:8080/v1".
	BaseURL string
	APIKey  string
	Model   string
	// Grammar is the GBNF text sent as the top-level "grammar" field of
	// every action request. It is mandatory on llama.cpp-family
	// servers (VerifyGrammar proves that at startup); the opt-in api
	// mode leaves it empty, sends no grammar and relies on the
	// strict-first, lenient-fallback client-side parsing.
	Grammar string

	// ContextWindow is the configured context size used for compaction
	// triggering (tokens); 0 disables.
	ContextWindow int

	// StallTimeout aborts a stream that received no bytes for this long
	// (a hung llama-server, a silently dropped cloud connection). 0
	// defaults to 5 minutes. A stalled stream once hung the agent
	// forever: no overall request timeout can cover streaming (long
	// generations run for minutes by design), so only inactivity can.
	// The budget is deliberately generous: on a local VLM the time to
	// the FIRST token includes the whole image prefill, which can
	// legitimately run minutes on CPU hardware — a watchdog tighter
	// than that killed healthy requests on real laptops and read as
	// "thinking forever" (the retry loop re-paid the prefill each
	// time, 3x over).
	StallTimeout time.Duration

	// HeaderTimeout bounds the wait for response HEADERS. llama.cpp-family
	// servers compute the whole prompt before writing a single byte —
	// on a CPU-only machine a big vision prefill can take minutes, and
	// the old fixed 120 s killed exactly those healthy requests (the
	// server was still computing when wingtip gave up, retried, and
	// re-paid the prefill 3 times over). Default 5 minutes, matching
	// the stall watchdog.
	HeaderTimeout time.Duration

	// OnFirstByte, when set, fires when the stream's first CONTENT
	// byte arrives — the exact boundary between the server-side
	// prefill (processing) and real generation (thinking). Called from
	// the reader goroutine.
	OnFirstByte func()

	// Log, when set, receives one line per completed stream with the
	// prefill and generation times separated — the two numbers that
	// distinguish "the model is slow" from "wingtip is broken" on a
	// real machine.
	Log func(format string, args ...any)

	HTTP *http.Client
}

func (c *Client) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	headers := c.HeaderTimeout
	if headers <= 0 {
		headers = 5 * time.Minute
	}
	return &http.Client{
		// transport-level bounds only: connect, TLS and the wait for
		// response HEADERS. A total-request Timeout here would kill
		// long streaming generations, which is worse than the bug.
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: headers,
			IdleConnTimeout:       90 * time.Second,
		},
	}
}

// stallReader wraps a streaming body and closes it once no bytes have
// arrived for the stall window — the only hang a Transport cannot see.
type stallReader struct {
	r     io.Reader
	last  atomic.Int64 // unix nanos of the last read
	stall time.Duration
	stop  chan struct{}
	sync.Once
	closer io.Closer // closes the underlying body, aborting the read
}

func newStallReader(body io.ReadCloser, stall time.Duration) *stallReader {
	sr := &stallReader{
		r:      body,
		stall:  stall,
		stop:   make(chan struct{}),
		closer: body,
	}
	sr.last.Store(time.Now().UnixNano())
	go func() {
		t := time.NewTicker(stall / 8)
		defer t.Stop()
		for {
			select {
			case <-sr.stop:
				return
			case <-t.C:
				if time.Since(time.Unix(0, sr.last.Load())) > stall {
					_ = sr.closer.Close() // aborts the blocked Read with a real error
					return
				}
			}
		}
	}()
	return sr
}

func (sr *stallReader) Read(p []byte) (int, error) {
	n, err := sr.r.Read(p)
	if n > 0 {
		sr.last.Store(time.Now().UnixNano())
	}
	return n, err
}

func (sr *stallReader) Close() error {
	sr.Do(func() { close(sr.stop) })
	return sr.closer.Close()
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

// llamaFamily reports whether llama-server-specific fields apply: every
// action request is grammar-constrained; free-text reasoning passes are
// not.
func (c *Client) llamaFamily(req Request) bool {
	return c.Grammar != "" && !req.Reasoning
}

// Complete streams one completion and returns the accumulated text.
// Cancelling ctx aborts the HTTP stream immediately (barge-in).
func (c *Client) Complete(ctx context.Context, req Request) (Response, error) {
	wr := c.wireRequest(req)
	text, usage, err := c.doStream(ctx, wr)
	if err != nil && isStreamOptionsRejection(err) {
		// server didn't like stream_options: retry without it
		wr.StreamOptions = nil
		text, usage, err = c.doStream(ctx, wr)
	}
	if err != nil {
		// the endpoint is the first thing to check (wrong base_url, a
		// server that died, a proxy) — an error without it sends the
		// user hunting
		return Response{}, fmt.Errorf("model server %s: %w", c.BaseURL, err)
	}
	return Response{Text: text, Usage: usage}, nil
}

func (c *Client) wireRequest(req Request) wireRequest {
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
	return wr
}

// The canary grammar admits exactly one string. No model answers a
// question about the weather with it, so a server that enforces grammars
// replies with CanaryReply and nothing else, while a server that ignores
// the grammar field answers the question.
const (
	CanaryGrammar = `root ::= "WINGTIP-GBNF-OK"`
	CanaryReply   = "WINGTIP-GBNF-OK"
)

// GrammarError reports a model server that cannot run wingtip: it does
// not enforce GBNF grammars, so nothing can guarantee that a turn is a
// valid action rather than prose.
type GrammarError struct {
	URL    string // endpoint that was checked
	Reason string // what it did wrong
}

func (e *GrammarError) Error() string {
	return fmt.Sprintf("model server %s %s. wingtip needs a llama.cpp-compatible server that enforces GBNF grammars on every request; "+
		"point [inference] base_url at a llama-server (`wingtip llama init` downloads and configures one)", e.URL, e.Reason)
}

// VerifyGrammar proves that the server at BaseURL enforces GBNF
// grammars and accepts wingtip's own grammar. wingtip runs it before the
// first task and in `wingtip doctor`. A transport failure is returned as
// a plain error; a server that rejects or ignores grammars as a
// *GrammarError.
func (c *Client) VerifyGrammar(ctx context.Context) error {
	if c.Grammar == "" {
		return &GrammarError{URL: c.BaseURL, Reason: "was given no grammar to enforce"}
	}
	// 1. enforcement: a grammar that only allows the canary string
	wr := c.wireRequest(Request{
		Messages:  []Message{UserText("Write one sentence about the weather.")},
		MaxTokens: 24,
	})
	wr.Grammar = CanaryGrammar
	text, _, err := c.doStream(ctx, wr)
	if err != nil && isStreamOptionsRejection(err) {
		// same body-validation quirk Complete retries through: a 400
		// about stream_options is not a grammar verdict
		wr.StreamOptions = nil
		text, _, err = c.doStream(ctx, wr)
	}
	if err != nil {
		if se, ok := err.(StatusError); ok {
			return &GrammarError{URL: c.BaseURL, Reason: fmt.Sprintf("rejected the grammar field (HTTP %d: %s)", se.Code, clamp(se.Body, 200))}
		}
		return fmt.Errorf("GBNF check against %s: %w", c.BaseURL, err)
	}
	if strings.TrimSpace(text) != CanaryReply {
		return &GrammarError{URL: c.BaseURL, Reason: fmt.Sprintf("ignored the grammar it was sent (replied %q where the grammar only allows %q)", clamp(strings.TrimSpace(text), 60), CanaryReply)}
	}
	// 2. wingtip's own grammar must parse on this server (a server that
	// rejects it would fail every task on its first request)
	wr = c.wireRequest(Request{Messages: []Message{UserText("Ready.")}, MaxTokens: 1})
	_, _, err = c.doStream(ctx, wr)
	if err != nil && isStreamOptionsRejection(err) {
		wr.StreamOptions = nil
		_, _, err = c.doStream(ctx, wr)
	}
	if err != nil {
		if se, ok := err.(StatusError); ok {
			return &GrammarError{URL: c.BaseURL, Reason: fmt.Sprintf("rejected wingtip's grammar (HTTP %d: %s)", se.Code, clamp(se.Body, 200))}
		}
		return fmt.Errorf("GBNF check against %s: %w", c.BaseURL, err)
	}
	return nil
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
	// the stall watchdog wraps the body for BOTH read paths (SSE and
	// plain): a stream that stops delivering bytes aborts with a real
	// error instead of hanging the agent until the heat death of the
	// machine
	stall := c.StallTimeout
	if stall <= 0 {
		stall = 5 * time.Minute
	}
	sbody := newStallReader(resp.Body, stall)
	defer sbody.Close()
	sent := time.Now()
	var genAt time.Time
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(sbody, 4096))
		return "", Usage{}, StatusError{Code: resp.StatusCode, Body: string(b)}
	}
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		// the server ignored "stream": true and answered in one piece:
		// the whole reply is one read, so first byte = end of prefill
		if c.OnFirstByte != nil {
			c.OnFirstByte()
		}
		out, usage, err := readPlain(sbody)
		c.logTiming(sent, time.Now(), len(out))
		return out, usage, err
	}

	var text strings.Builder
	var usage Usage
	sc := bufio.NewScanner(sbody)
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
		// the first content byte is the prefill/generation boundary:
		// everything before it was the server digesting the prompt
		// (and the image), everything after is real thinking. Fire the
		// phase switch exactly once, off the reader goroutine's path.
		if genAt.IsZero() {
			genAt = time.Now()
			if c.OnFirstByte != nil {
				// synchronous: the phase flip must be visible BEFORE
				// the stream ends, or a fast reply shows "processing"
				// (or nothing) where the user just saw generation
				c.OnFirstByte()
			}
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
	c.logTiming(sent, genAt, text.Len())
	return text.String(), usage, nil
}

// logTiming separates the two halves of a model roundtrip: the wait for
// the first byte (the server digesting the prompt and the image —
// "processing") and the generation that follows ("thinking"). On a
// real machine these numbers tell the user WHICH side is slow.
func (c *Client) logTiming(sent, genAt time.Time, chars int) {
	if c.Log == nil {
		return
	}
	pre, gen := time.Since(sent), time.Duration(0)
	if !genAt.IsZero() {
		pre, gen = genAt.Sub(sent), time.Since(genAt)
	}
	c.Log("model: prefill %.1fs + generation %.1fs (%d chars)",
		pre.Seconds(), gen.Seconds(), chars)
}

// readPlain parses a non-streaming chat completion.
func readPlain(r io.Reader) (string, Usage, error) {
	b, err := io.ReadAll(io.LimitReader(r, 64<<20))
	if err != nil {
		return "", Usage{}, err
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return "", Usage{}, fmt.Errorf("model server sent neither an event stream nor a JSON completion: %s", clamp(string(b), 200))
	}
	if out.Error != nil {
		return "", Usage{}, fmt.Errorf("model server error: %s", out.Error.Message)
	}
	var usage Usage
	if out.Usage != nil {
		usage.PromptTokens = out.Usage.PromptTokens
		usage.CompletionTokens = out.Usage.CompletionTokens
	}
	if len(out.Choices) == 0 {
		return "", usage, nil
	}
	return out.Choices[0].Message.Content, usage, nil
}

// ImageTokenCost is the flat token cost one screenshot is estimated to
// occupy in the context. It feeds BOTH the compaction trigger estimate
// and the image-summarization cutoff, so the two stay consistent: a
// cutoff computed against a different per-image cost than the estimator
// would fire the wrong compaction type.
const ImageTokenCost = 1200

// EstimateTokens approximates the token footprint of a transcript for
// compaction triggering (chars/4 + 1.2k per image). Servers that report
// real usage override this.
func EstimateTokens(msgs []Message) int {
	t := 0
	for _, m := range msgs {
		t += len(m.Text())/4 + 4
		for _, p := range m.Parts {
			if p.Image != nil {
				t += ImageTokenCost
			}
		}
	}
	return t
}
