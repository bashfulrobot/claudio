package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// History lists every conversation Claude Code kept a transcript for, so a
// session that is no longer in `claude agents` (an interactive one that was
// closed, a background one removed with `claude rm`) can still be found and
// brought back. Resuming forks the conversation into a new background session
// in its folder, the same move resumeParked makes from a snapshot.

const (
	historyMaxAge   = 90 * 24 * time.Hour // older transcripts are not listed
	historyMaxItems = 300                 // newest first, so the cap drops the oldest
	historyChunk    = 64 << 10            // head and tail read per transcript
)

// validUUID is the file stem of a transcript. It keeps a resume id from
// carrying a path separator or a glob character into the lookup.
var validUUID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// HistoryItem is one past conversation, as the UI needs it.
type HistoryItem struct {
	UUID       string `json:"uuid"`
	Title      string `json:"title"`
	Cwd        string `json:"cwd"`
	Repo       string `json:"repo,omitempty"`
	Worktree   string `json:"worktree,omitempty"`
	Updated    string `json:"updated"` // RFC3339 transcript mtime
	FolderGone bool   `json:"folderGone,omitempty"`
	Host       string `json:"host,omitempty"`
}

type historyMeta struct {
	title, cwd string
	ok         bool // false: no user message or no folder, so nothing to resume
}

type historyKey struct {
	path  string
	mtime int64
	size  int64
}

var (
	historyCacheMu sync.Mutex
	historyCache   = map[historyKey]historyMeta{}
)

// readHistoryMeta pulls the title and folder out of a transcript by reading
// only its first and last chunk: a transcript can run to many megabytes and
// the list is rebuilt on a timer. cwd is on every message record, so the head
// has it; the custom or AI title and last prompt are rewritten as the
// conversation goes, so the tail has the current ones.
func readHistoryMeta(path string, size int64) historyMeta {
	f, err := os.Open(path)
	if err != nil {
		return historyMeta{}
	}
	defer f.Close()

	head := make([]byte, min(size, historyChunk))
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	tail := head
	if size > historyChunk {
		tail = make([]byte, historyChunk)
		n, _ := f.ReadAt(tail, size-historyChunk)
		tail = tail[:n]
		// The tail starts mid-line; drop the partial first line.
		if i := bytes.IndexByte(tail, '\n'); i >= 0 {
			tail = tail[i+1:]
		}
	}

	var m historyMeta
	var custom, ai, prompt, firstUser string
	scan := func(data []byte, first bool) {
		for line := range bytes.SplitSeq(data, []byte("\n")) {
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			var r struct {
				Type        string `json:"type"`
				Cwd         string `json:"cwd"`
				CustomTitle string `json:"customTitle"`
				AITitle     string `json:"aiTitle"`
				LastPrompt  string `json:"lastPrompt"`
				IsSidechain bool   `json:"isSidechain"`
				Message     struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &r) != nil {
				continue
			}
			if first && m.cwd == "" && r.Cwd != "" {
				m.cwd = r.Cwd
			}
			switch r.Type {
			case "custom-title":
				custom = r.CustomTitle
			case "ai-title":
				ai = r.AITitle
			case "last-prompt":
				prompt = r.LastPrompt
			case "user":
				if first && firstUser == "" && !r.IsSidechain {
					firstUser = userText(r.Message.Content)
				}
			}
		}
	}
	scan(head, true)
	if size > historyChunk {
		scan(tail, false)
	}

	for _, t := range []string{custom, ai, prompt, firstUser} {
		if t = oneLine(t); t != "" {
			m.title = t
			break
		}
	}
	m.ok = m.cwd != "" && (m.title != "" || firstUser != "")
	if m.title == "" {
		m.title = "(untitled)"
	}
	return m
}

// userText is the plain text of a user message: a string, or the first text
// block of a content array. Tool results and attachments have none.
func userText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		for _, b := range blocks {
			if b.Type == "text" && b.Text != "" {
				return b.Text
			}
		}
	}
	return ""
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}

// hiddenHistory is the set of conversation uuids that already show elsewhere:
// every session `claude agents` lists, and every handoff that took one over.
func hiddenHistory(sessions []Session) map[string]bool {
	hidden := map[string]bool{}
	for _, s := range sessions {
		if s.SessionID != "" {
			hidden[s.SessionID] = true
		}
	}
	for _, h := range allHandoffs() {
		if u := h.get("session_uuid"); u != "" {
			hidden[u] = true
		}
	}
	return hidden
}

// listHistory returns past conversations that are in no other list, newest
// first. sessions is the current `claude agents --all` output.
func listHistory(sessions []Session) []HistoryItem {
	out := []HistoryItem{} // never nil, so the API answers [] and not null
	dir := claudeConfigDir()
	if dir == "" {
		return out
	}
	hidden := hiddenHistory(sessions)
	files, _ := filepath.Glob(filepath.Join(dir, "projects", "*", "*.jsonl"))
	cutoff := time.Now().Add(-historyMaxAge)

	type cand struct {
		path  string
		uuid  string
		mtime time.Time
		size  int64
	}
	var cands []cand
	for _, f := range files {
		uuid := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if !validUUID.MatchString(uuid) || hidden[uuid] {
			continue
		}
		fi, err := os.Stat(f)
		if err != nil || fi.Size() == 0 || fi.ModTime().Before(cutoff) {
			continue
		}
		cands = append(cands, cand{f, uuid, fi.ModTime(), fi.Size()})
	}
	sort.Slice(cands, func(i, j int) bool { return cands[i].mtime.After(cands[j].mtime) })

	live := map[historyKey]bool{}
	for _, c := range cands {
		if len(out) >= historyMaxItems {
			break
		}
		k := historyKey{c.path, c.mtime.UnixNano(), c.size}
		live[k] = true
		historyCacheMu.Lock()
		m, hit := historyCache[k]
		historyCacheMu.Unlock()
		if !hit {
			m = readHistoryMeta(c.path, c.size)
			historyCacheMu.Lock()
			historyCache[k] = m
			historyCacheMu.Unlock()
		}
		if !m.ok {
			continue
		}
		_, err := os.Stat(m.cwd)
		item := HistoryItem{
			UUID:       c.uuid,
			Title:      m.title,
			Cwd:        m.cwd,
			Updated:    c.mtime.UTC().Format(time.RFC3339),
			FolderGone: err != nil,
		}
		if repo, wt, ok := splitWorktreeCwd(m.cwd); ok {
			item.Repo, item.Worktree = repo, wt
		} else {
			item.Repo = filepath.Base(m.cwd)
		}
		out = append(out, item)
	}

	// Drop cache entries for transcripts that changed or went away.
	historyCacheMu.Lock()
	for k := range historyCache {
		if !live[k] {
			delete(historyCache, k)
		}
	}
	historyCacheMu.Unlock()
	return out
}

// resumeHistory forks a past conversation into a new background session in
// its folder. The folder must exist and sit under a configured root, so a
// transcript on disk never widens where claudio launches sessions.
func resumeHistory(claudeBin, gitBin string, roots []string, uuid string) error {
	if !validUUID.MatchString(uuid) {
		return fmt.Errorf("invalid conversation id %q", uuid)
	}
	path := findTranscript(uuid)
	if path == "" {
		return fmt.Errorf("no saved conversation %s", uuid)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	m := readHistoryMeta(path, fi.Size())
	if !m.ok {
		return fmt.Errorf("conversation %s has no folder or messages to resume", uuid)
	}
	if st, err := os.Stat(m.cwd); err != nil || !st.IsDir() {
		return fmt.Errorf("folder is gone: %s", m.cwd)
	}
	if !underRoots(m.cwd, roots) {
		return fmt.Errorf("folder is not under a configured root: %s", m.cwd)
	}
	if sessions, err := listSessions(claudeBin); err == nil {
		for _, s := range sessions {
			if s.SessionID == uuid && !s.Disconnected {
				return fmt.Errorf("already running as %q", s.Name)
			}
		}
	}
	if err := ensureTrusted(gitBin, m.cwd); err != nil {
		return fmt.Errorf("could not trust folder: %w", err)
	}
	name := slugFor(m.title, uuid[:8])
	args := []string{"--bg", "--name", name, "--remote-control", name, "--resume", uuid, "--fork-session"}
	return launchBackground(claudeBin, m.cwd, name, args)
}
