// Package llmtest provides a scripted mock OpenAI-compatible streaming
// server used by wingtip's unit and e2e tests. It records every request
// (messages, images, grammar, cache_prompt) and replies with canned SSE
// delta sequences. Like llama-server it enforces the GBNF canary wingtip
// probes servers with; set Grammarless to emulate a server that ignores
// the grammar field.
package llmtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"

	"github.com/exec-architect0/wingtip/internal/protocol"
)

// CanaryGrammar mirrors llm.CanaryGrammar (the test in internal/llm
// asserts that the two stay identical).
const CanaryGrammar = `root ::= "WINGTIP-GBNF-OK"`

// Recorded is one captured request body (decoded enough to assert on).
type Recorded struct {
	Raw         string
	Model       string
	Grammar     string
	CachePrompt bool
	MaxTokens   int
	Messages    []RecMessage
}

// RecMessage is a recorded chat message.
type RecMessage struct {
	Role   string `json:"role"`
	Text   string `json:"text"`
	Images int    `json:"images"`
}

type wireReq struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string      `json:"role"`
		Content interface{} `json:"content"`
	} `json:"messages"`
	Grammar      string `json:"grammar"`
	CachePrompt  *bool  `json:"cache_prompt"`
	MaxTokens    int    `json:"max_tokens"`
	StreamOption *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// Script is one scripted response: the full assistant text to stream out.
type Script struct {
	Text   string
	Status int // non-200 replies with this status and Body
	Body   string
	Slow   bool // stream slowly so ctx cancellation can interrupt
	// Delay holds the ENTIRE reply (headers included) before the first
	// byte — a model server whose prefill takes a while. The client
	// must wait a healthy-but-slow server out, not kill it.
	Delay time.Duration
}

// Server is the scripted mock.
type Server struct {
	// Grammarless emulates a server that ignores the grammar field: the
	// canary probe gets the scripted text instead of the forced reply.
	Grammarless bool
	// RejectGrammar, when non-zero, rejects every request that carries a
	// grammar field with this HTTP status (a server without GBNF support).
	RejectGrammar int
	// BadGrammarStatus, when non-zero, rejects every grammar other than
	// the canary with this HTTP status (a server whose GBNF dialect cannot
	// parse wingtip's grammar).
	BadGrammarStatus int
	// Strict makes every scripted reply to a grammar-constrained request
	// pass the wingtip protocol parser first, like a real grammar-
	// constrained server could only produce valid turns.
	Strict bool

	mu        sync.Mutex
	srv       *httptest.Server
	scripts   []Script
	requests  []Recorded
	callCount int
}

// New launches a mock at /v1/chat/completions with the given script list
// (consumed in order; the last script repeats forever).
func New(scripts ...Script) *Server {
	s := &Server{scripts: scripts}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handle)
	s.srv = httptest.NewServer(mux)
	return s
}

// NewOn is New bound to a fixed address: the standalone mock-model
// binary for full-stack e2e runs needs a predictable endpoint for the
// real wingtip binary's config.
func NewOn(addr string, scripts ...Script) (*Server, error) {
	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{scripts: scripts}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handle)
	srv := httptest.NewUnstartedServer(mux)
	srv.Listener = l
	srv.Start()
	s.srv = srv
	return s, nil
}

// handle is the scripted endpoint (shared by New and NewOn).
func (s *Server) handle(w http.ResponseWriter, r *http.Request) {

	body, _ := io.ReadAll(r.Body)
	rec := decode(body)
	s.mu.Lock()
	s.requests = append(s.requests, rec)
	script := Script{}
	switch {
	case rec.Grammar != "" && s.RejectGrammar != 0:
		script.Status = s.RejectGrammar
		script.Body = `{"error":{"message":"this server has no grammar support"}}`
	case rec.Grammar == CanaryGrammar && !s.Grammarless:
		script.Text = "WINGTIP-GBNF-OK" // the grammar forces this
	case rec.Grammar != "" && s.BadGrammarStatus != 0:
		script.Status = s.BadGrammarStatus
		script.Body = `{"error":{"message":"grammar parse error"}}`
	case rec.Grammar != "" && rec.MaxTokens == 1:
		// wingtip's grammar-acceptance probe: the grammar compiled
		// and one token is enough (no script consumed)
	default:
		s.callCount++
		idx := s.callCount - 1
		if len(s.scripts) > 0 {
			if idx < len(s.scripts) {
				script = s.scripts[idx]
			} else {
				script = s.scripts[len(s.scripts)-1]
			}
		}
		if s.Strict && script.Status == 0 && !s.Grammarless && rec.Grammar != "" {
			// only replies to GRAMMAR-CONSTRAINED requests must be
			// valid turns — a real grammar server cannot produce
			// anything else. Free-text requests (the @T reasoning
			// pass, compaction) legitimately get plain text, and the
			// old check here rejected exactly those with a 500.
			if _, err := protocol.Parse(script.Text); err != nil {
				s.mu.Unlock()
				http.Error(w, "scripted reply is not a turn the wingtip grammar allows: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}
	s.mu.Unlock()
	if script.Delay > 0 {
		time.Sleep(script.Delay)
	}
	if script.Status != 0 {
		w.WriteHeader(script.Status)
		fmt.Fprint(w, script.Body)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	streamOut(w, script)
}

func streamOut(w http.ResponseWriter, script Script) {
	flusher, _ := w.(http.Flusher)
	text := script.Text
	chunkSize := 24
	if script.Slow {
		chunkSize = 2
	}
	for len(text) > 0 {
		n := chunkSize
		if n > len(text) {
			n = len(text)
		}
		chunk := text[:n]
		text = text[n:]
		fmt.Fprintf(w, "data: %s\n\n", sseDelta(chunk))
		if flusher != nil {
			flusher.Flush()
		}
		if script.Slow {
			time.Sleep(30 * time.Millisecond)
		}
	}
	fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":5}}\n\n")
	if flusher != nil {
		flusher.Flush()
	}
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func sseDelta(content string) string {
	c, _ := json.Marshal(content)
	return fmt.Sprintf(`{"choices":[{"delta":{"content":%s}}]}`, string(c))
}

func decode(body []byte) Recorded {
	var w wireReq
	_ = json.Unmarshal(body, &w)
	rec := Recorded{
		Raw:         string(body),
		Model:       w.Model,
		Grammar:     w.Grammar,
		CachePrompt: w.CachePrompt != nil && *w.CachePrompt,
		MaxTokens:   w.MaxTokens,
	}
	for _, m := range w.Messages {
		rm := RecMessage{Role: m.Role}
		switch content := m.Content.(type) {
		case string:
			rm.Text = content
		default:
			if parts, ok := content.([]interface{}); ok {
				for _, p := range parts {
					if pm, ok := p.(map[string]interface{}); ok {
						switch pm["type"] {
						case "text":
							if t, ok := pm["text"].(string); ok {
								rm.Text += t
							}
						case "image_url":
							rm.Images++
						}
					}
				}
			}
		}
		rec.Messages = append(rec.Messages, rm)
	}
	return rec
}

// URL returns the base URL ending in /v1.
func (s *Server) URL() string { return s.srv.URL + "/v1" }

// Close shuts the server down.
func (s *Server) Close() { s.srv.Close() }

// Requests returns recorded requests.
func (s *Server) Requests() []Recorded {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Recorded, len(s.requests))
	copy(out, s.requests)
	return out
}

// Count returns the number of requests served.
func (s *Server) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.callCount
}
