package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Host commands: run one shell command on this machine, for the things
// claude itself cannot do (sudo, an auth flow, anything outside its
// permissions). Off unless -allow-shell is set, because claudio has no auth
// of its own: whoever can reach the port can run anything as the claudio user.
// Stdlib only, so there is no pty: a program that insists on a terminal (a
// password prompt, vim) will not work; one that reads stdin will.
const (
	maxShellCommand = 4000
	maxShellOutput  = 256 << 10 // bytes kept per job; older output is dropped
	maxShellInput   = 4000
	maxShellJobs    = 20 // finished jobs kept, oldest evicted first
	shellTimeout    = 30 * time.Minute
)

type shellJob struct {
	ID      string    `json:"id"`
	Command string    `json:"command"`
	Cwd     string    `json:"cwd"`
	Started time.Time `json:"started"`

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	out     []byte
	dropped int // bytes trimmed off the front of out
	done    bool
	exit    int
	errMsg  string
	killed  bool
}

// shellView is the JSON shape of a job. Output is returned from offset
// `since` (counted from the start of all output ever produced), so a poller
// only transfers what is new.
type shellView struct {
	ID      string    `json:"id"`
	Command string    `json:"command"`
	Cwd     string    `json:"cwd"`
	Started time.Time `json:"started"`
	Running bool      `json:"running"`
	Exit    *int      `json:"exit,omitempty"`
	Error   string    `json:"error,omitempty"`
	Output  string    `json:"output"`
	Offset  int       `json:"offset"` // pass back as ?since= on the next poll
}

func (j *shellJob) view(since int, withOutput bool) shellView {
	j.mu.Lock()
	defer j.mu.Unlock()
	v := shellView{ID: j.ID, Command: j.Command, Cwd: j.Cwd, Started: j.Started, Running: !j.done, Error: j.errMsg}
	if j.done {
		e := j.exit
		v.Exit = &e
	}
	total := j.dropped + len(j.out)
	v.Offset = total
	if withOutput {
		if since < j.dropped {
			since = j.dropped
		}
		if since > total {
			since = total
		}
		v.Output = strings.ToValidUTF8(string(j.out[since-j.dropped:]), "�")
	}
	return v
}

type shellWriter struct{ j *shellJob }

func (w shellWriter) Write(p []byte) (int, error) {
	w.j.mu.Lock()
	defer w.j.mu.Unlock()
	w.j.out = append(w.j.out, p...)
	if over := len(w.j.out) - maxShellOutput; over > 0 {
		w.j.out = w.j.out[over:]
		w.j.dropped += over
	}
	return len(p), nil
}

type shellJobs struct {
	mu    sync.Mutex
	jobs  []*shellJob // oldest first
	nextN int
}

func (sj *shellJobs) get(id string) *shellJob {
	sj.mu.Lock()
	defer sj.mu.Unlock()
	for _, j := range sj.jobs {
		if j.ID == id {
			return j
		}
	}
	return nil
}

// add registers j and evicts the oldest finished jobs beyond maxShellJobs.
// A running job is never evicted.
func (sj *shellJobs) add(j *shellJob) {
	sj.mu.Lock()
	defer sj.mu.Unlock()
	sj.nextN++
	j.ID = strconv.Itoa(sj.nextN)
	sj.jobs = append(sj.jobs, j)
	for len(sj.jobs) > maxShellJobs {
		evicted := false
		for i, o := range sj.jobs {
			o.mu.Lock()
			done := o.done
			o.mu.Unlock()
			if done {
				sj.jobs = append(sj.jobs[:i], sj.jobs[i+1:]...)
				evicted = true
				break
			}
		}
		if !evicted {
			return
		}
	}
}

func (sj *shellJobs) list() []*shellJob {
	sj.mu.Lock()
	defer sj.mu.Unlock()
	return append([]*shellJob(nil), sj.jobs...)
}

// startShell runs command under bash -c in cwd, in its own process group so a
// stop reaches the children too.
func startShell(jobs *shellJobs, command, cwd string) (*shellJob, error) {
	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = cwd
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	j := &shellJob{Command: command, Cwd: cwd, Started: time.Now(), cmd: cmd}
	cmd.Stdout = shellWriter{j}
	cmd.Stderr = shellWriter{j}
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	j.stdin = in
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	jobs.add(j)

	timer := time.AfterFunc(shellTimeout, func() {
		j.mu.Lock()
		j.errMsg = "timed out after " + shellTimeout.String()
		j.mu.Unlock()
		killShell(j)
	})
	go func() {
		err := cmd.Wait()
		timer.Stop()
		j.mu.Lock()
		defer j.mu.Unlock()
		j.done = true
		var ee *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &ee):
			j.exit = ee.ExitCode() // -1 when killed by a signal
			if j.killed && j.errMsg == "" {
				j.errMsg = "stopped"
			}
		default:
			j.exit = -1
			j.errMsg = err.Error()
		}
	}()
	return j, nil
}

func killShell(j *shellJob) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.done || j.cmd.Process == nil {
		return
	}
	j.killed = true
	_ = syscall.Kill(-j.cmd.Process.Pid, syscall.SIGKILL)
}

// GET  /api/shell            -> recent jobs, newest first, no output
// POST /api/shell            -> {"cwd","command"} start a job
// GET  /api/shell/{id}       -> job with output from ?since=<offset>
// POST /api/shell/{id}/input -> {"text"} written to stdin plus a newline
// POST /api/shell/{id}/stop  -> kill the job's process group
func (s *Server) handleShell(w http.ResponseWriter, r *http.Request) {
	if !s.allowShell {
		writeError(w, http.StatusForbidden, "host commands are disabled; start claudio with -allow-shell")
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/shell"), "/")
	parts := []string{}
	if rest != "" {
		parts = strings.Split(rest, "/")
	}

	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		jobs := s.shell.list()
		out := make([]shellView, 0, len(jobs))
		for i := len(jobs) - 1; i >= 0; i-- {
			out = append(out, jobs[i].view(0, false))
		}
		writeJSON(w, http.StatusOK, out)

	case len(parts) == 0 && r.Method == http.MethodPost:
		var body struct {
			Cwd     string `json:"cwd"`
			Command string `json:"command"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		body.Command = strings.TrimSpace(body.Command)
		if body.Command == "" {
			writeError(w, http.StatusBadRequest, "command is required")
			return
		}
		if len(body.Command) > maxShellCommand {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("command is over %d bytes", maxShellCommand))
			return
		}
		cwd := expandHome(strings.TrimSpace(body.Cwd))
		if cwd == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				writeError(w, http.StatusBadRequest, "cwd is required")
				return
			}
			cwd = home
		} else if !underRoots(cwd, s.roots) {
			writeError(w, http.StatusBadRequest, "folder is not under a configured root")
			return
		}
		j, err := startShell(&s.shell, body.Command, cwd)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusAccepted, j.view(0, true))

	case len(parts) == 1 && r.Method == http.MethodGet:
		j := s.shell.get(parts[0])
		if j == nil {
			writeError(w, http.StatusNotFound, "no such job")
			return
		}
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		writeJSON(w, http.StatusOK, j.view(max(since, 0), true))

	case len(parts) == 2 && parts[1] == "input" && r.Method == http.MethodPost:
		j := s.shell.get(parts[0])
		if j == nil {
			writeError(w, http.StatusNotFound, "no such job")
			return
		}
		var body struct {
			Text string `json:"text"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Text) > maxShellInput {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		j.mu.Lock()
		done := j.done
		j.mu.Unlock()
		if done {
			writeError(w, http.StatusBadRequest, "job has finished")
			return
		}
		if _, err := io.WriteString(j.stdin, body.Text+"\n"); err != nil {
			writeError(w, http.StatusBadRequest, "stdin is closed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "sent"})

	case len(parts) == 2 && parts[1] == "stop" && r.Method == http.MethodPost:
		j := s.shell.get(parts[0])
		if j == nil {
			writeError(w, http.StatusNotFound, "no such job")
			return
		}
		killShell(j)
		writeJSON(w, http.StatusOK, map[string]string{"status": "stopped"})

	default:
		writeError(w, http.StatusNotFound, "not found")
	}
}
