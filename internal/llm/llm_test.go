package llm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/llm/llmtest"
)

func TestStreamText(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "\"opening firefox\" /C 500 250\n"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "qwen25-vl", Grammar: "root ::= /C"}
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{Sys("s"), UserText("u")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "\"opening firefox\" /C 500 250\n" {
		t.Fatalf("text %q", resp.Text)
	}
	// grammar mode: llama fields present
	rec := mock.Requests()[0]
	if rec.Grammar != "root ::= /C" {
		t.Errorf("grammar not sent: %q", rec.Grammar)
	}
	if !rec.CachePrompt {
		t.Error("cache_prompt must be true in grammar mode")
	}
	if len(rec.Messages) != 2 || rec.Messages[0].Role != "system" || rec.Messages[1].Role != "user" {
		t.Errorf("messages %v", rec.Messages)
	}
}

// The mock must force the same canary string wingtip asks for.
func TestMockCanaryMatches(t *testing.T) {
	if llmtest.CanaryGrammar != CanaryGrammar {
		t.Fatalf("mock canary %q differs from %q", llmtest.CanaryGrammar, CanaryGrammar)
	}
}

// A llama.cpp-style server enforces the canary and accepts wingtip's own
// grammar; neither probe consumes a scripted turn.
func TestVerifyGrammarOK(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "/D\n"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "m", Grammar: "root ::= x"}
	if err := c.VerifyGrammar(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqs := mock.Requests()
	if len(reqs) != 2 {
		t.Fatalf("want 2 probe requests, got %d", len(reqs))
	}
	if reqs[0].Grammar != CanaryGrammar || reqs[1].Grammar != "root ::= x" {
		t.Errorf("probe grammars: %q / %q", reqs[0].Grammar, reqs[1].Grammar)
	}
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("go")}})
	if err != nil || resp.Text != "/D\n" {
		t.Fatalf("first real turn after the probes: %q, %v", resp.Text, err)
	}
}

// A server that answers the question instead of the forced string is not
// enforcing grammars: wingtip refuses it before any task runs.
func TestVerifyGrammarIgnored(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "The weather is lovely today."})
	defer mock.Close()
	mock.Grammarless = true
	c := &Client{BaseURL: mock.URL(), Model: "m", Grammar: "root ::= x"}
	err := c.VerifyGrammar(context.Background())
	ge, ok := err.(*GrammarError)
	if !ok {
		t.Fatalf("want *GrammarError, got %#v", err)
	}
	if !strings.Contains(ge.Reason, "ignored the grammar") || !strings.Contains(err.Error(), mock.URL()) {
		t.Fatalf("unhelpful error: %v", err)
	}
	if !strings.Contains(err.Error(), "GBNF") {
		t.Fatalf("the error must name what the server needs: %v", err)
	}
}

// A server that rejects the grammar field outright (not llama.cpp, or a
// build without grammar support) is refused with its own message.
func TestVerifyGrammarRejected(t *testing.T) {
	mock := llmtest.New()
	defer mock.Close()
	mock.RejectGrammar = 400
	c := &Client{BaseURL: mock.URL(), Model: "m", Grammar: "root ::= x"}
	err := c.VerifyGrammar(context.Background())
	ge, ok := err.(*GrammarError)
	if !ok || !strings.Contains(ge.Reason, "rejected the grammar field") || !strings.Contains(ge.Reason, "no grammar support") {
		t.Fatalf("want a rejection GrammarError carrying the server message, got %#v", err)
	}
}

// The canary passes but wingtip's own grammar does not parse on this
// server: refuse as well, instead of failing every task on turn one.
func TestVerifyGrammarOwnGrammarRejected(t *testing.T) {
	mock := llmtest.New()
	defer mock.Close()
	mock.BadGrammarStatus = 400
	c := &Client{BaseURL: mock.URL(), Model: "m", Grammar: "root ::= x"}
	err := c.VerifyGrammar(context.Background())
	ge, ok := err.(*GrammarError)
	if !ok || !strings.Contains(ge.Reason, "rejected wingtip's grammar") {
		t.Fatalf("want an own-grammar GrammarError, got %#v", err)
	}
}

// An unreachable server is a transport problem, not a grammar verdict.
func TestVerifyGrammarUnreachable(t *testing.T) {
	c := &Client{BaseURL: "http://127.0.0.1:1/v1", Grammar: "root ::= x"}
	err := c.VerifyGrammar(context.Background())
	if err == nil {
		t.Fatal("expected an error")
	}
	if _, ok := err.(*GrammarError); ok {
		t.Fatalf("an unreachable server must not be reported as grammarless: %v", err)
	}
	if !strings.Contains(err.Error(), "GBNF check") {
		t.Fatalf("error should say what was being checked: %v", err)
	}
	c.Grammar = ""
	if _, ok := c.VerifyGrammar(context.Background()).(*GrammarError); !ok {
		t.Fatal("no grammar configured must be a GrammarError")
	}
}

// A server that ignores "stream": true and answers in one JSON body is
// still usable.
func TestNonStreamingReply(t *testing.T) {
	var got strings.Builder
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.Write(body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"/D\n"}}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	}))
	defer srv.Close()
	c := &Client{BaseURL: srv.URL + "/v1", Model: "m", Grammar: "root ::= x"}
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "/D\n" || resp.Usage.PromptTokens != 7 || resp.Usage.CompletionTokens != 2 {
		t.Fatalf("response: %+v", resp)
	}
	if !strings.Contains(got.String(), `"grammar":"root ::= x"`) {
		t.Error("grammar must be sent regardless of streaming support")
	}
}

func TestReasoningSkipsGrammar(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "deep thoughts"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "m", Grammar: "root ::= x"}
	_, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("why")}, Reasoning: true})
	if err != nil {
		t.Fatal(err)
	}
	if mock.Requests()[0].Grammar != "" {
		t.Error("reasoning requests must not be grammar-constrained")
	}
}

func TestImageParts(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "/T\n"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "m"}
	img := []byte{0xff, 0xd8, 0xff, 0x00}
	_, err := c.Complete(context.Background(), Request{
		Messages: []Message{User(
			Part{Text: "look"},
			Part{Image: &ImageRef{Data: img, Mime: "image/jpeg"}},
		)},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := mock.Requests()[0]
	if len(rec.Messages) != 1 || rec.Messages[0].Images != 1 {
		t.Fatalf("image not recorded: %+v", rec.Messages)
	}
	if rec.Messages[0].Text != "look" {
		t.Fatalf("text %q", rec.Messages[0].Text)
	}
	// the wire form carries a data URL
	if !strings.Contains(rec.Raw, "\"data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(img)) {
		t.Error("data URL missing from wire form")
	}
}

func TestContextCancelAbortsStream(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: strings.Repeat("x", 120), Slow: true})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "m"}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Complete(ctx, Request{Messages: []Message{UserText("go")}})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("stream did not abort quickly on cancel")
	}
}

func TestServerErrorSurfaces(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Status: 500, Body: `{"error":"model missing"}`})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "m"}
	_, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	// Complete wraps every error with the endpoint — the status must
	// still be reachable through the chain
	var se StatusError
	if !errors.As(err, &se) || se.Code != 500 {
		t.Fatalf("want StatusError 500 through the wrap, got %#v", err)
	}
	if !strings.Contains(err.Error(), c.BaseURL) {
		t.Fatalf("error must name the endpoint: %v", err)
	}
}

func TestEstimateTokens(t *testing.T) {
	n := EstimateTokens([]Message{
		UserText(strings.Repeat("a", 400)), // 100
		User(Part{Image: &ImageRef{Data: []byte{1}}}),
	})
	if n != 100+4+4+1200 {
		t.Fatalf("estimate %d", n)
	}
}

// TestStalledStreamAborts pins the watchdog: a server that accepts the
// request, streams a little, then goes silent used to hang the agent
// FOREVER — no overall request timeout can cover streaming (long
// generations run minutes by design), so only inactivity can, and none
// was watched.
func TestStalledStreamAborts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"par\"}}]}\n\n")
		fl.Flush()
		// then go silent, keeping the connection open — the hang
		<-r.Context().Done()
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, StallTimeout: 300 * time.Millisecond}
	start := time.Now()
	_, err := c.Complete(context.Background(), Request{
		Messages: []Message{{Role: "user", Parts: []Part{{Text: "hi"}}}},
	})
	if err == nil {
		t.Fatal("a stalled stream must abort with an error")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("abort took %v — the watchdog never fired", elapsed)
	}
	t.Logf("stalled stream aborted after %v: %v", time.Since(start), err)
}

// TestStreamFirstBytePhase pins the processing/thinking boundary: a
// server that holds its whole reply before the first byte (a CPU
// prefill) must leave OnFirstByte unfired, and it must fire the
// moment the first content arrives — the event the UI uses to flip
// "processing" to "thinking". The field report demanded the split:
// a minutes-long prefill read as "thinking forever".
func TestStreamFirstBytePhase(t *testing.T) {
	// a server that waits, then streams
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	var fired atomic.Int64
	c := &Client{BaseURL: srv.URL, OnFirstByte: func() { fired.Store(time.Now().UnixNano()) }}
	start := time.Now()
	if _, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("x")}}); err != nil {
		t.Fatal(err)
	}
	at := fired.Load()
	if at == 0 {
		t.Fatal("OnFirstByte never fired — the UI can never leave the processing state")
	}
	elapsed := time.Duration(at - start.UnixNano())
	if elapsed < 200*time.Millisecond {
		t.Errorf("OnFirstByte fired after %v, but the server held the reply 250ms — it must fire on the FIRST byte, not the request", elapsed)
	}
}
