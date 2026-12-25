// Package llmtest provides a scripted mock OpenAI-compatible streaming
// server used by wingtip's unit and e2e tests. It records every request
// (messages, images, grammar, cache_prompt) and replies with canned SSE
// delta sequences.
package llmtest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"time"
)

// Recorded is one captured request body (decoded enough to assert on).
type Recorded struct {
	Raw         string
	Model       string
	Grammar     string
	CachePrompt bool
	Messages    []RecMessage
}

// RecMessage is a recorded chat message.
type RecMessage struct {
	Role   string
	Text   string
	Images int
}

type wireReq struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string      `json:"role"`
		Content interface{} `json:"content"`
	} `json:"messages"`
	Grammar      string `json:"grammar"`
	CachePrompt  *bool  `json:"cache_prompt"`
	StreamOption *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// Script is one scripted response: the full assistant text to stream out.
type Script struct {
	Text   string
	Status int    // non-200 replies with this status and Body
	Body   string
	Slow   bool // stream slowly so ctx cancellation can interrupt
}

// Server is the scripted mock.
type Server struct {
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
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := decode(body)
		s.mu.Lock()
		s.requests = append(s.requests, rec)
		s.callCount++
		idx := s.callCount - 1
		script := Script{}
		if len(s.scripts) > 0 {
			if idx < len(s.scripts) {
				script = s.scripts[idx]
			} else {
				script = s.scripts[len(s.scripts)-1]
			}
		}
		s.mu.Unlock()
		if script.Status != 0 {
			w.WriteHeader(script.Status)
			fmt.Fprint(w, script.Body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		streamOut(w, script)
	})
	s.srv = httptest.NewServer(mux)
	return s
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
