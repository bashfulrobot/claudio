package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func shellServer(t *testing.T, allow bool) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	s := NewServer("claude", "git", []string{root}, "here", nil)
	s.allowShell = allow
	return s, root
}

func shellReq(s *Server, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func waitShell(t *testing.T, s *Server, id string) shellView {
	t.Helper()
	for range 100 {
		var v shellView
		rec := shellReq(s, http.MethodGet, "/api/shell/"+id, "")
		if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		if !v.Running {
			return v
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("job did not finish")
	return shellView{}
}

func TestShellDisabledByDefault(t *testing.T) {
	s, root := shellServer(t, false)
	rec := shellReq(s, http.MethodPost, "/api/shell", `{"cwd":"`+root+`","command":"echo hi"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if len(s.shell.list()) != 0 {
		t.Fatal("a job was started while disabled")
	}
}

func TestShellRunsAndReportsExit(t *testing.T) {
	s, root := shellServer(t, true)
	rec := shellReq(s, http.MethodPost, "/api/shell", `{"cwd":"`+root+`","command":"pwd; echo err >&2; exit 3"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	var started shellView
	_ = json.Unmarshal(rec.Body.Bytes(), &started)
	v := waitShell(t, s, started.ID)
	if v.Exit == nil || *v.Exit != 3 {
		t.Fatalf("exit = %v, want 3", v.Exit)
	}
	if !strings.Contains(v.Output, "err") || !strings.Contains(v.Output, "/") {
		t.Fatalf("output = %q, want stdout and stderr", v.Output)
	}
	// incremental poll returns only what is past the offset
	var tail shellView
	rec = shellReq(s, http.MethodGet, "/api/shell/"+v.ID+"?since="+strconv.Itoa(v.Offset), "")
	_ = json.Unmarshal(rec.Body.Bytes(), &tail)
	if tail.Output != "" {
		t.Fatalf("tail = %q, want empty", tail.Output)
	}
}

func TestShellRefusesFolderOutsideRoots(t *testing.T) {
	s, _ := shellServer(t, true)
	rec := shellReq(s, http.MethodPost, "/api/shell", `{"cwd":"/etc","command":"echo hi"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestShellInputAndStop(t *testing.T) {
	s, root := shellServer(t, true)
	rec := shellReq(s, http.MethodPost, "/api/shell", `{"cwd":"`+root+`","command":"read x; echo got:$x"}`)
	var j shellView
	_ = json.Unmarshal(rec.Body.Bytes(), &j)
	if r := shellReq(s, http.MethodPost, "/api/shell/"+j.ID+"/input", `{"text":"abc"}`); r.Code != http.StatusOK {
		t.Fatalf("input: %d %s", r.Code, r.Body)
	}
	v := waitShell(t, s, j.ID)
	if !strings.Contains(v.Output, "got:abc") {
		t.Fatalf("output = %q", v.Output)
	}

	rec = shellReq(s, http.MethodPost, "/api/shell", `{"cwd":"`+root+`","command":"sleep 60"}`)
	_ = json.Unmarshal(rec.Body.Bytes(), &j)
	shellReq(s, http.MethodPost, "/api/shell/"+j.ID+"/stop", "")
	v = waitShell(t, s, j.ID)
	if v.Error != "stopped" {
		t.Fatalf("error = %q, want stopped", v.Error)
	}
}

func TestShellBlocksCrossSiteWrites(t *testing.T) {
	s, root := shellServer(t, true)
	req := httptest.NewRequest(http.MethodPost, "/api/shell", strings.NewReader(`{"cwd":"`+root+`","command":"echo hi"}`))
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || len(s.shell.list()) != 0 {
		t.Fatalf("status = %d, jobs = %d", rec.Code, len(s.shell.list()))
	}
}
