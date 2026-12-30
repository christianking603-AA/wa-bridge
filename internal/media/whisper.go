package media

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// Whisper talks to deploy/whisper/transcribe.py, a long-running Python
// process that holds the speech model in memory. It runs offline: the model
// is a folder on disk and the worker's unit has no network.
type Whisper struct {
	Python  string // the venv's python
	Script  string // transcribe.py
	Model   string // model folder (CTranslate2 format)
	Threads int

	mu  sync.Mutex
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
}

// Transcript is what the model heard.
type Transcript struct {
	Text      string
	Language  string
	Duration  float64
	Truncated bool
}

// Available reports whether the model and runtime are installed.
func (w *Whisper) Available() error {
	if w == nil {
		return errors.New("speech to text is not configured")
	}
	for _, p := range []string{w.Python, w.Script, w.Model} {
		if _, err := os.Stat(p); err != nil {
			return fmt.Errorf("speech to text is not installed (%s missing)", p)
		}
	}
	return nil
}

func (w *Whisper) start() error {
	threads := w.Threads
	if threads <= 0 {
		threads = 4
	}
	cmd := exec.Command(w.Python, "-I", w.Script, w.Model, strconv.Itoa(threads))
	cmd.Env = []string{"HF_HUB_OFFLINE=1", "OMP_NUM_THREADS=" + strconv.Itoa(threads), "PATH=/usr/bin:/bin", "HOME=/nonexistent"}
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	w.cmd, w.in, w.out = cmd, in, bufio.NewReaderSize(out, 1<<20)
	var ready struct {
		Ready bool `json:"ready"`
	}
	line, err := w.readLine(3 * time.Minute)
	if err == nil {
		err = json.Unmarshal(line, &ready)
	}
	if err != nil || !ready.Ready {
		w.stop()
		if err == nil {
			err = errors.New("model did not load")
		}
		return fmt.Errorf("starting speech to text: %w", err)
	}
	return nil
}

func (w *Whisper) stop() {
	if w.cmd == nil {
		return
	}
	_ = w.in.Close()
	_ = w.cmd.Process.Kill()
	_ = w.cmd.Wait()
	w.cmd, w.in, w.out = nil, nil, nil
}

// Warm loads the model now rather than on the first recording.
func (w *Whisper) Warm() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd != nil {
		return nil
	}
	return w.start()
}

// Close stops the Python process.
func (w *Whisper) Close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stop()
}

func (w *Whisper) readLine(timeout time.Duration) ([]byte, error) {
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	r := w.out
	go func() {
		b, err := r.ReadBytes('\n')
		ch <- res{b, err}
	}()
	select {
	case x := <-ch:
		return x.b, x.err
	case <-time.After(timeout):
		return nil, errors.New("timed out")
	}
}

// Transcribe turns one audio or video file into text. maxSeconds caps how
// much of a long recording is transcribed.
func (w *Whisper) Transcribe(ctx context.Context, path string, duration float64, maxSeconds int) (Transcript, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cmd == nil {
		if err := w.start(); err != nil {
			return Transcript{}, err
		}
	}
	req, _ := json.Marshal(map[string]any{"path": path, "max_seconds": maxSeconds})
	if _, err := w.in.Write(append(req, '\n')); err != nil {
		w.stop()
		return Transcript{}, err
	}
	// CPU transcription runs several times faster than real time; allow
	// generously for long recordings and a busy machine.
	limit := float64(maxSeconds)
	if duration > 0 && duration < limit {
		limit = duration
	}
	timeout := 2*time.Minute + time.Duration(limit*1.5)*time.Second
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < timeout {
		timeout = time.Until(dl)
	}
	line, err := w.readLine(timeout)
	if err != nil {
		// The process may be stuck or half way through an answer: start
		// afresh next time.
		w.stop()
		return Transcript{}, fmt.Errorf("speech to text: %w", err)
	}
	var out struct {
		OK        bool    `json:"ok"`
		Text      string  `json:"text"`
		Language  string  `json:"language"`
		Duration  float64 `json:"duration"`
		Truncated bool    `json:"truncated"`
		Error     string  `json:"error"`
	}
	if err := json.Unmarshal(line, &out); err != nil {
		w.stop()
		return Transcript{}, fmt.Errorf("speech to text: unreadable answer")
	}
	if !out.OK {
		return Transcript{}, errors.New(out.Error)
	}
	return Transcript{Text: out.Text, Language: out.Language, Duration: out.Duration, Truncated: out.Truncated}, nil
}
