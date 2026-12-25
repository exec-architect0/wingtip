package memory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemPromptIncludesIndexes(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "firefox-search.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	skills, notes, personality := Load(Dirs{Config: dir})
	if personality != "" {
		t.Fatalf("unexpected personality %q", personality)
	}
	if len(skills) != 1 || skills[0].Title != "firefox-search" {
		t.Fatalf("%+v", skills)
	}
	p := SystemPrompt(skills, notes, nil, "Be terse.")
	for _, want := range []string{"firefox-search", "Be terse.", "@C x y", "@D", "@W sec", "0..1000"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestRecordOutcomePersists(t *testing.T) {
	dir := t.TempDir()
	if err := RecordOutcome(Dirs{State: dir}, "open firefox and search", "DONE: @C"); err != nil {
		t.Fatal(err)
	}
	ms := ListMemories(Dirs{State: dir})
	if len(ms) != 1 {
		t.Fatalf("%+v", ms)
	}
	b, _ := os.ReadFile(ms[0].Path)
	if !strings.Contains(string(b), "GOAL: open firefox and search") {
		t.Fatalf("%s", b)
	}
}
