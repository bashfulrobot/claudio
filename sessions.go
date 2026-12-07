package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// spawnGrace bounds how long spawnSession waits for `claude --bg` to either
// exit (an argv/git error) or settle into the background before the HTTP
// handler gives up and treats it as a successful launch. `claude --bg`
// itself returns almost immediately once it has forked; this window exists
// to catch the failure case, not to slow down the success case.
const spawnGrace = 3 * time.Second

// maxPromptBytes caps the initial-prompt field -- long prompts belong in the
// session itself, not the spawn call, and this keeps argv well inside ARG_MAX.
const maxPromptBytes = 4000

// worktreeCwdMarker is the path segment Claude Code's own -w/--worktree flag
// uses for every worktree it creates: <repo>/.claude/worktrees/<name>.
const worktreeCwdMarker = "/.claude/worktrees/"

var (
	allowedModels = map[string]bool{
		"sonnet": true, "opus": true, "fable": true, "haiku": true,
	}
	allowedEfforts = map[string]bool{
		"low": true, "medium": true, "high": true, "xhigh": true, "max": true,
	}
	// bypassPermissions is included deliberately: a spawned session can
	// already reach it by being instructed to add
	// --dangerously-skip-permissions itself, so this isn't a new capability,
	// and spawn options never persist across sessions (see index.html).
	allowedPermissionModes = map[string]bool{
		"acceptEdits": true, "auto": true, "bypassPermissions": true,
		"manual": true, "dontAsk": true, "plan": true,
	}
)

// Session mirrors one entry of `claude agents --json`, plus two
// claudio-computed fields.
type Session struct {
	PID       int    `json:"pid"`
	ID        string `json:"id"`
	Cwd       string `json:"cwd"`
	Kind      string `json:"kind"`
	StartedAt int64  `json:"startedAt"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	State     string `json:"state"`
	// WaitingFor is only set when State is "blocked" (or Status is
	// "waiting") -- a short human-readable reason from claude's own status
	// classifier, e.g. "permission prompt". Confirmed live against
	// `claude agents --json` for a session paused on a Bash permission
	// prompt; not documented, so treat the exact string as best-effort.
	WaitingFor string `json:"waitingFor,omitempty"`

	// Repo and Worktree do NOT come from `claude agents --json` -- they're
	// derived by splitting Cwd on the "/.claude/worktrees/" convention
	// Claude Code's own -w/--worktree flag uses, so the phone UI can show
	// "myrepo ⑂ my-worktree" instead of a full path that just ellipsizes.
	// Display-only: this is a heuristic on a path convention Anthropic
	// controls and could change, so nothing here may branch on it.
	Repo     string `json:"repo,omitempty"`
	Worktree string `json:"worktree,omitempty"`

	// Disconnected is true when no process backs the session (PID is 0):
	// stopped, finished, or orphaned by a supervisor restart. The
	// conversation is still on disk, so it can be resumed or deleted.
	Disconnected bool `json:"disconnected"`

	// URL opens the live session in claude.ai/code (the iOS app claims the
	// same link). Empty when the session has no Remote Control bridge.
	URL string `json:"url,omitempty"`

	// Host names the claudio instance the session runs on. Set by the server,
	// never by `claude agents`.
	Host string `json:"host,omitempty"`
}

// SpawnOptions are the optional per-session overrides the web UI's
// collapsed "Options" panel can set. Every field left at its zero value is
// omitted from the claude invocation entirely, so claude falls through to
// whatever ~/.claude/settings.json already says -- there is no sentinel
// "default" value threaded through this struct.
type SpawnOptions struct {
	Model          string `json:"model"`
	Effort         string `json:"effort"`
	PermissionMode string `json:"permissionMode"`
	Prompt         string `json:"prompt"`
	// Worktree is *bool, not bool: the default is true (worktree-by-default),
	// and a plain bool zero-values to false when the JSON key is absent,
	// which would silently invert that default for any client that omits
	// it. nil means "use the default"; only an explicit false disables it.
	Worktree *bool `json:"worktree"`
}

// SpawnResult reports what spawnSession actually did, beyond the plain
// success/error today's callers expect -- worktree-by-default is only
// honest if the caller is told when isolation silently didn't happen.
type SpawnResult struct {
	Name         string `json:"name"`
	Worktree     string `json:"worktree,omitempty"`        // name actually passed to --worktree
	WorktreeSkip string `json:"worktreeSkipped,omitempty"` // why -w was omitted, if it was
}

// validateSpawnOptions rejects anything that could be parsed as a new CLI
// flag instead of the value it's meant to be. exec.Command takes an argv
// slice with no shell involved, so there's no quoting/metacharacter
// injection -- but claude's OWN argument parser is still an injection
// surface: a model value of "--dangerously-skip-permissions" or
// "--settings /tmp/evil.json" is parsed by claude as a brand new flag on a
// process holding the caller's real subscription credentials and tool
// permissions. claudio binds to a Tailscale IP, so anything on the tailnet
// can POST this JSON directly -- the <select> elements in the web UI are a
// convenience, not the security boundary; this allowlist is.
func validateSpawnOptions(name string, opts SpawnOptions) error {
	if strings.HasPrefix(name, "-") {
		return fmt.Errorf("session name must not start with '-'")
	}
	if opts.Model != "" && !allowedModels[opts.Model] {
		return fmt.Errorf("unknown model %q", opts.Model)
	}
	if opts.Effort != "" && !allowedEfforts[opts.Effort] {
		return fmt.Errorf("unknown effort level %q", opts.Effort)
	}
	if opts.PermissionMode != "" && !allowedPermissionModes[opts.PermissionMode] {
		return fmt.Errorf("unknown permission mode %q", opts.PermissionMode)
	}
	if len(opts.Prompt) > maxPromptBytes {
		return fmt.Errorf("initial prompt too long (max %d bytes)", maxPromptBytes)
	}
	if strings.ContainsRune(opts.Prompt, 0) {
		return fmt.Errorf("initial prompt must not contain NUL bytes")
	}
	return nil
}

// capWriter is a size-bounded, concurrency-safe io.Writer for capturing a
// spawned child's stderr. A plain *bytes.Buffer isn't safe here: assigning
// any non-*os.File to cmd.Stderr makes os/exec spawn its own copier
// goroutine, and spawnSession's bounded-wait timeout path reads the buffer
// from the HTTP handler's goroutine concurrently with that copier -- a data
// race. The cap also keeps a chatty or looping child from growing this
// unboundedly while claudio waits it out.
type capWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if remain := w.max - w.buf.Len(); remain > 0 {
		if remain > len(p) {
			remain = len(p)
		}
		w.buf.Write(p[:remain])
	}
	// Always report the full length written, even though it was truncated:
	// returning a short count would make os/exec treat this as a write
	// error and tear down the child's stderr pipe early.
	return len(p), nil
}

func (w *capWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// splitWorktreeCwd derives claudio's display-only Repo/Worktree labels from
// a session's cwd, per the Session.Worktree doc comment above.
func splitWorktreeCwd(cwd string) (repo, worktree string, ok bool) {
	repo, worktree, found := strings.Cut(cwd, worktreeCwdMarker)
	if !found || repo == "" || worktree == "" {
		return "", "", false
	}
	return repo, worktree, true
}

// listSessions shells out to `claude agents --json --all`, which lists every
// interactive and background Claude Code session for this user (no TTY
// required), including stopped and finished ones. Callers tell running from
// disconnected sessions with Session.Disconnected.
func listSessions(claudeBin string) ([]Session, error) {
	cmd := exec.Command(claudeBin, "agents", "--json", "--all")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("claude agents --json --all: %w (stderr: %s)", err, stderr.String())
	}

	var sessions []Session
	if err := json.Unmarshal(stdout.Bytes(), &sessions); err != nil {
		return nil, fmt.Errorf("parsing claude agents output: %w", err)
	}

	for i := range sessions {
		sessions[i].Disconnected = sessions[i].PID == 0
		if !sessions[i].Disconnected {
			sessions[i].URL = bridgeURL(claudeConfigDir(), sessions[i].PID, sessions[i].SessionID)
		}
		if repo, wt, ok := splitWorktreeCwd(sessions[i].Cwd); ok {
			sessions[i].Repo = repo
			sessions[i].Worktree = wt
		}
	}

	return sessions, nil
}

// bridgeURL builds the claude.ai/code link for a running session. Claude Code
// records the Remote Control id as bridgeSessionId in <config>/sessions/<pid>.json.
// The file is keyed by pid, so the sessionId must match: a reused pid then
// yields no link instead of another session's.
func bridgeURL(configDir string, pid int, sessionID string) string {
	if configDir == "" || pid <= 0 {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(configDir, "sessions", strconv.Itoa(pid)+".json"))
	if err != nil {
		return ""
	}
	var f struct {
		BridgeSessionID string `json:"bridgeSessionId"`
		SessionID       string `json:"sessionId"`
	}
	if json.Unmarshal(data, &f) != nil || f.SessionID != sessionID {
		return ""
	}
	if !strings.HasPrefix(f.BridgeSessionID, "session_") || strings.ContainsAny(f.BridgeSessionID, "/?#. ") {
		return ""
	}
	return "https://claude.ai/code/" + f.BridgeSessionID
}

// spawnSession launches a new detached, backgrounded Claude Code session in
// cwd, registered under name for both `claude agents` and Anthropic's
// Remote Control (claude.ai/code, iOS app). It intentionally does not use
// -p/--print: this is a full interactive-equivalent session, not a one-shot.
//
// Unless opts.Worktree is explicitly false, the session is isolated into a
// git worktree by default (see gitWorktreeSupport in git.go) so that
// concurrent sessions spawned from the phone never share a checkout and
// stomp on each other's uncommitted work.
func spawnSession(claudeBin, gitBin, cwd, name string, opts SpawnOptions) (SpawnResult, error) {
	res := SpawnResult{}

	info, err := os.Stat(cwd)
	if err != nil {
		return res, fmt.Errorf("folder does not exist: %s", cwd)
	}
	if !info.IsDir() {
		return res, fmt.Errorf("not a directory: %s", cwd)
	}
	if name == "" {
		name = filepath.Base(cwd)
	}
	res.Name = name

	if err := validateSpawnOptions(name, opts); err != nil {
		return res, err
	}

	// `claude --bg` has no terminal to show the workspace trust dialog, so an
	// untrusted folder fails with "Workspace not trusted". Record trust first.
	if err := ensureTrusted(gitBin, cwd); err != nil {
		return res, fmt.Errorf("could not trust folder: %w", err)
	}

	args := []string{"--bg", "--name", name, "--remote-control", name}
	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	if opts.Effort != "" {
		args = append(args, "--effort", opts.Effort)
	}
	if opts.PermissionMode != "" {
		args = append(args, "--permission-mode", opts.PermissionMode)
	}

	wantWorktree := opts.Worktree == nil || *opts.Worktree
	if wantWorktree {
		if ok, repoRoot, reason := gitWorktreeSupport(gitBin, cwd); ok {
			wt := worktreeName(gitBin, repoRoot, name)
			// Always the long form with an explicit value: -w/--worktree
			// takes an OPTIONAL value, so a bare -w immediately followed by
			// the positional prompt below would have claude's parser
			// swallow the prompt text as the worktree name instead.
			args = append(args, "--worktree", wt)
			res.Worktree = wt
		} else {
			res.WorktreeSkip = reason
		}
	} else {
		res.WorktreeSkip = "disabled"
	}

	if opts.Prompt != "" {
		// "--" must come last, after every flag including --worktree, so a
		// prompt that happens to start with "-" is taken as the positional
		// prompt argument rather than parsed as yet another flag.
		args = append(args, "--", opts.Prompt)
	}

	return res, launchBackground(claudeBin, cwd, name, args)
}

// launchBackground runs `claude <args>` in cwd as a detached process and waits
// a bounded time for it to either fail or settle. args must hold --bg.
func launchBackground(claudeBin, cwd, name string, args []string) error {
	cmd := exec.Command(claudeBin, args...)
	cmd.Dir = cwd
	// Detach into its own session/process group so it survives past the
	// lifetime of this HTTP request and isn't killed if claudio restarts.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Stdin = nil
	cmd.Stdout = nil
	stderr := &capWriter{max: 4096}
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("failed to launch claude: %w", err)
	}

	// Bounded wait, not fire-and-forget: worktree-by-default adds a git
	// mutation (worktree add) to every spawn that can fail for reasons
	// unrelated to what the user typed -- a name collision the pre-check in
	// worktreeName missed, a repo with no commits yet, a detached HEAD, an
	// unwritable .claude/worktrees. `claude --bg` returns almost immediately
	// once it has successfully forked into the background, and an argv/git
	// error exits fast too, so waiting a few seconds turns "spawn sometimes
	// silently does nothing" into a real error message without meaningfully
	// slowing down the success path.
	done := make(chan error, 1) // buffered: the timeout branch below must not leak a blocked sender
	go func() { done <- cmd.Wait() }()

	select {
	case werr := <-done:
		if werr != nil {
			return fmt.Errorf("claude exited immediately: %w (stderr: %s)", werr, stderr.String())
		}
	case <-time.After(spawnGrace):
		// Still running past the grace period: treat it as a successful
		// background launch and keep reaping in a detached goroutine so it
		// doesn't become a zombie. Do not touch stderr from here once the
		// HTTP handler may have already returned and read it -- log only.
		go func() {
			if werr := <-done; werr != nil {
				log.Printf("claude --bg for %q exited after the grace period: %v (stderr: %s)", name, werr, stderr.String())
			}
		}()
	}

	return nil
}

// findSession returns the listed session with the given short id. Every
// per-session command checks it first, so only ids claude itself reported
// ever reach an argv.
func findSession(claudeBin, id string) (Session, error) {
	sessions, err := listSessions(claudeBin)
	if err != nil {
		return Session{}, err
	}
	for _, s := range sessions {
		if s.ID == id {
			return s, nil
		}
	}
	return Session{}, fmt.Errorf("no known claude session with id %q", id)
}

// killSession permanently deletes the background session identified by id
// (the short `id` field from `claude agents --json`, not its pid), including
// its worktree if it has one.
//
// This uses `claude rm <id>`, a real subcommand that isn't listed in
// `claude --help` but is documented at code.claude.com/docs/en/agent-view
// and confirmed working via `claude rm --help` on this install. It's the
// same primitive the interactive agent view's Ctrl+X-twice binding uses.
//
// Signaling the worker process directly does NOT work: background sessions
// run under a `claude bg-pty-host` supervisor owned by a long-lived daemon
// that transparently relaunches a killed worker (new pid, same session)
// within seconds — confirmed by hand, SIGTERM'ing both the worker and its
// immediate pty-host parent were each silently undone by a respawn. `rm`
// is the actual sanctioned way to make a session go away for good.
func killSession(claudeBin string, id string) error {
	if _, err := findSession(claudeBin, id); err != nil {
		return err
	}

	var stderr bytes.Buffer
	cmd := exec.Command(claudeBin, "rm", id)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("claude rm %s: %w (stderr: %s)", id, err, stderr.String())
	}
	return nil
}

// stopSession stops the background session identified by id, keeping its
// conversation intact so it can be resumed later with `claude attach <id>`.
// Unlike killSession/`claude rm`, this does NOT delete the session's
// worktree, and the session stays listed as disconnected afterward.
func stopSession(claudeBin string, id string) error {
	if _, err := findSession(claudeBin, id); err != nil {
		return err
	}

	var stderr bytes.Buffer
	cmd := exec.Command(claudeBin, "stop", id)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("claude stop %s: %w (stderr: %s)", id, err, stderr.String())
	}
	return nil
}

// resumeSession restarts a disconnected session under the same id with
// `claude respawn <id>`, which reopens its saved conversation. Already
// running sessions are refused so a double tap cannot restart live work.
func resumeSession(claudeBin string, id string) error {
	s, err := findSession(claudeBin, id)
	if err != nil {
		return err
	}
	if !s.Disconnected {
		return fmt.Errorf("session %q is already running", id)
	}

	var stderr bytes.Buffer
	cmd := exec.Command(claudeBin, "respawn", id)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("claude respawn %s: %w (stderr: %s)", id, err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// connectSession attaches Remote Control to a running session that has none.
// Claude Code cannot enable it from outside a live process, so this stops the
// session and starts its saved conversation again with --remote-control. The
// new session gets a new id and a Remote Control link, and the stopped
// original stays listed as disconnected. A turn in progress is cut off.
// If the relaunch fails, the original is respawned so the session is not lost.
func connectSession(claudeBin, gitBin string, roots []string, id string) error {
	s, err := findSession(claudeBin, id)
	if err != nil {
		return err
	}
	if s.Disconnected {
		return fmt.Errorf("session %q is not running; Resume it instead", id)
	}
	if s.URL != "" {
		return fmt.Errorf("session %q already has Remote Control", id)
	}
	// The uuid ends the argv, so it must look like one and never like a flag.
	if !uuidRe.MatchString(s.SessionID) {
		return fmt.Errorf("session %q has no saved conversation to reopen", id)
	}
	if fi, err := os.Stat(s.Cwd); err != nil || !fi.IsDir() {
		return fmt.Errorf("folder is gone: %s", s.Cwd)
	}
	// Any live session can connect, wherever it runs: the folder comes from
	// claude's own session list and is already running. Writing trust into
	// ~/.claude.json stays confined to the configured roots, so a folder outside
	// them is relaunched on the trust it already has. If it has none, the launch
	// fails and the original is respawned.
	if underRoots(s.Cwd, roots) {
		if err := ensureTrusted(gitBin, s.Cwd); err != nil {
			return fmt.Errorf("could not trust folder: %w", err)
		}
	}
	name := s.Name
	if name == "" || strings.HasPrefix(name, "-") {
		name = s.ID // a name starting with "-" could be read as a flag
	}
	if err := stopSession(claudeBin, id); err != nil {
		return err
	}
	args := []string{"--bg", "--name", name, "--remote-control", name, "--resume", s.SessionID}
	if err := launchBackground(claudeBin, s.Cwd, name, args); err != nil {
		if rerr := resumeSession(claudeBin, id); rerr != nil {
			return fmt.Errorf("%w (and the original could not be restarted: %v)", err, rerr)
		}
		return fmt.Errorf("%w (the original was restarted without Remote Control)", err)
	}
	return nil
}

// maxBulkIDs bounds one bulk request: each id costs a `claude` subprocess.
const maxBulkIDs = 50

// BulkResult is the per-session outcome of a bulk action. One failure, such
// as `claude rm` refusing to drop a worktree with unpushed commits, must not
// hide the others, so errors are reported per id.
type BulkResult struct {
	ID    string `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// bulkAction applies "remove" or "resume" to each id in turn. Sequential on
// purpose: `claude rm` and `respawn` both go through one supervisor, and a
// predictable order keeps the failure messages attributable.
func bulkAction(claudeBin, gitBin, action string, ids []string) ([]BulkResult, error) {
	var run func(string) error
	switch action {
	case "remove":
		run = func(id string) error { return killSession(claudeBin, id) }
	case "resume":
		run = func(id string) error { return resumeSession(claudeBin, id) }
	case "park":
		run = func(id string) error { _, err := parkSession(claudeBin, gitBin, id); return err }
	default:
		return nil, fmt.Errorf("unknown bulk action %q", action)
	}
	return runBulk(ids, run)
}

// runBulk applies run to each distinct id in order and reports every outcome
// on its own, so one refusal never hides the others. It is shared by the
// session, parked and history bulk endpoints.
func runBulk(ids []string, run func(string) error) ([]BulkResult, error) {
	if len(ids) == 0 {
		return nil, fmt.Errorf("no ids given")
	}
	if len(ids) > maxBulkIDs {
		return nil, fmt.Errorf("too many items (max %d)", maxBulkIDs)
	}
	seen := make(map[string]bool, len(ids))
	results := make([]BulkResult, 0, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		r := BulkResult{ID: id, OK: true}
		if err := run(id); err != nil {
			r.OK = false
			r.Error = err.Error()
		}
		results = append(results, r)
	}
	return results, nil
}
