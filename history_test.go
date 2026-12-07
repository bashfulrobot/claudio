package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestListHistory(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	t.Setenv("RC_MGMT_HANDOFF_DIR", t.TempDir())
	work := t.TempDir()
	proj := filepath.Join(cfg, "projects", "p")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(uuid, body string) {
		if err := os.WriteFile(filepath.Join(proj, uuid+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const a = "11111111-1111-1111-1111-111111111111"
	const b = "22222222-2222-2222-2222-222222222222"
	const c = "33333333-3333-3333-3333-333333333333"
	const d = "44444444-4444-4444-4444-444444444444"
	write(a, `{"type":"user","cwd":"`+work+`","message":{"content":"first words"}}`+"\n"+
		`{"type":"custom-title","customTitle":"my title","sessionId":"x"}`+"\n")
	write(b, `{"type":"user","cwd":"`+work+`","message":{"content":[{"type":"text","text":"hello   there"}]}}`+"\n")
	write(c, `{"type":"user","cwd":"`+work+`","message":{"content":"listed elsewhere"}}`+"\n")
	write(d, `{"type":"summary"}`+"\n") // no folder, no message: not resumable

	got := listHistory([]Session{{SessionID: c}})
	titles := map[string]string{}
	for _, h := range got {
		titles[h.UUID] = h.Title
	}
	if len(got) != 2 || titles[a] != "my title" || titles[b] != "hello there" {
		t.Fatalf("got %+v", got)
	}
}

func TestRunBulkReportsEachItem(t *testing.T) {
	res, err := runBulk([]string{"a", "bad", "a"}, func(id string) error {
		if id == "bad" {
			return os.ErrPermission
		}
		return nil
	})
	if err != nil || len(res) != 2 || !res[0].OK || res[1].OK || res[1].Error == "" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if _, err := runBulk(nil, nil); err == nil {
		t.Fatal("empty ids accepted")
	}
}

func TestResumeHistoryRejectsBadID(t *testing.T) {
	if err := resumeHistory("claude", "git", nil, "../etc/passwd"); err == nil {
		t.Fatal("want error")
	}
}
