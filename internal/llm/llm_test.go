package llm

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/exec-architect0/wingtip/internal/llm/llmtest"
)

func TestStreamText(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "\"opening firefox\" @C 500 250\n"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "qwen25-vl", Grammar: "root ::= @C"}
	resp, err := c.Complete(context.Background(), Request{Messages: []Message{Sys("s"), UserText("u")}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Text != "\"opening firefox\" @C 500 250\n" {
		t.Fatalf("text %q", resp.Text)
	}
	// grammar mode: llama fields present
	rec := mock.Requests()[0]
	if rec.Grammar != "root ::= @C" {
		t.Errorf("grammar not sent: %q", rec.Grammar)
	}
	if !rec.CachePrompt {
		t.Error("cache_prompt must be true in grammar mode")
	}
	if len(rec.Messages) != 2 || rec.Messages[0].Role != "system" || rec.Messages[1].Role != "user" {
		t.Errorf("messages %v", rec.Messages)
	}
}

func TestCloudModeNoLlamaFields(t *testing.T) {
	mock := llmtest.New(llmtest.Script{Text: "prose answer"})
	defer mock.Close()
	c := &Client{BaseURL: mock.URL(), Model: "gpt-6.1", Grammar: ""} // cloud: no grammar
	_, err := c.Complete(context.Background(), Request{Messages: []Message{UserText("hi")}})
	if err != nil {
		t.Fatal(err)
	}
	rec := mock.Requests()[0]
	if rec.Grammar != "" || rec.CachePrompt {
		t.Error("cloud mode must not send llama-isms")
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
	mock := llmtest.New(llmtest.Script{Text: "@T\n"})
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
	mock := llmtest.New(llmtest.Script{Text: strings.Repeat("x", 2000), Slow: true})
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
	se, ok := err.(StatusError)
	if !ok || se.Code != 500 {
		t.Fatalf("want StatusError 500, got %#v", err)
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
