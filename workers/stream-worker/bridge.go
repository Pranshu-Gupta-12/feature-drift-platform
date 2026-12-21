package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"sync"
	"time"
)

// The Python bridge (ADR-0003): one long-lived child process running
// bridge/drift_bridge.py, which calls the frozen drift_engine.compute with
// DetectorConfig(). NDJSON over stdin/stdout, one request at a time.

const (
	bridgeProtocolVersion = 1
	// maxBridgeResponseBytes bounds one response line. Responses carry only
	// the report (a few hundred bytes per feature, at most 1,000 features),
	// so this is a safety limit, not a buffer size: lines are read
	// incrementally.
	maxBridgeResponseBytes = 64 << 20
	// startupStderrLines keeps the last stderr lines written before the
	// handshake (import errors) for the fatal start-up error. Nothing has
	// been sent to the process at that point, so they cannot contain
	// feature values. After the handshake, stderr is discarded unread.
	startupStderrLines   = 20
	startupStderrLineMax = 512
)

// bridgeErrorKind classifies a failed request.
type bridgeErrorKind uint8

const (
	// bridgeEngineError: the frozen engine rejected the input (e.g.
	// InvalidBaselineError, InputLimitError). Deterministic for the same
	// window, so retrying cannot help: the window is SKIPPED (R4).
	bridgeEngineError bridgeErrorKind = iota + 1
	// bridgeTransient: timeout, EOF, crash, malformed response, protocol or
	// internal error. The process has been killed and restarted; the same
	// window is retried, bounded by BRIDGE_MAX_ATTEMPTS (R5).
	bridgeTransient
	// bridgeFatal: the process could not be (re)started or failed its
	// handshake. The worker exits non-zero.
	bridgeFatal
)

type bridgeError struct {
	kind    bridgeErrorKind
	errType string // engine error class, or a fixed token for other failures
	msg     string // never contains feature values
}

func (e *bridgeError) Error() string {
	return fmt.Sprintf("bridge %s: %s", e.errType, e.msg)
}

func bridgeErrorOf(err error) (*bridgeError, bool) {
	var be *bridgeError
	ok := errors.As(err, &be)
	return be, ok
}

// Response wire types (decoded strictly).
type bridgeDetectorResult struct {
	MetricType  string   `json:"metric_type"`
	Value       *float64 `json:"value"`
	PValue      *float64 `json:"p_value"` // decoded for strictness; never stored
	Status      string   `json:"status"`
	Approximate bool     `json:"approximate"`
}

type bridgeFeatureResult struct {
	Name            string                 `json:"name"`
	FeatureType     string                 `json:"feature_type"`
	WindowCount     int64                  `json:"window_count"`
	BaselineCount   int64                  `json:"baseline_count"`
	InvalidCount    int64                  `json:"invalid_count"`
	DetectorResults []bridgeDetectorResult `json:"detector_results"`
}

type bridgeReport struct {
	Features []bridgeFeatureResult `json:"features"`
}

type bridgeExclusion struct {
	Feature string `json:"feature"`
	Reason  string `json:"reason"`
}

type bridgeWireError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type bridgeResponse struct {
	ID       string            `json:"id"`
	OK       *bool             `json:"ok"`
	Report   *bridgeReport     `json:"report,omitempty"`
	Excluded []bridgeExclusion `json:"excluded,omitempty"`
	Error    *bridgeWireError  `json:"error,omitempty"`
}

type bridgeHandshake struct {
	Ready         *bool `json:"ready"`
	FormatVersion *int  `json:"format_version"`
}

// computeResult is a successful bridge response.
type computeResult struct {
	Report   bridgeReport
	Excluded []bridgeExclusion
}

// bridge supervises the Python child process.
type bridge struct {
	python, script string
	timeout        time.Duration
	startTimeout   time.Duration
	log            *slog.Logger

	mu     sync.Mutex // one request at a time
	proc   *bridgeProc
	nextID uint64
}

type bridgeProc struct {
	cmd    *exec.Cmd
	stdin  *os.File // parent's write end
	stdout *os.File // parent's read end
	reader *bufio.Reader
	exited chan struct{}

	stderrMu   sync.Mutex
	stderrTail []string
	handshaken bool
}

func newBridge(python, script string, timeout time.Duration, log *slog.Logger) *bridge {
	return &bridge{python: python, script: script, timeout: timeout, startTimeout: bridgeStartupTimeout, log: log}
}

// Start launches the process and waits for its handshake. A failure is
// fatal for the worker.
func (b *bridge) Start() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.startLocked(); err != nil {
		return err
	}
	b.log.Info("bridge started", "event", "bridge_started", "pid", b.proc.cmd.Process.Pid)
	return nil
}

func (b *bridge) startLocked() error {
	p, err := b.spawn()
	if err != nil {
		return &bridgeError{kind: bridgeFatal, errType: "start_failed", msg: err.Error()}
	}
	if err := p.handshake(b.startTimeout); err != nil {
		p.kill()
		tail := p.stderrSnapshot()
		msg := err.Error()
		if len(tail) > 0 {
			msg += "; stderr: " + joinLines(tail)
		}
		return &bridgeError{kind: bridgeFatal, errType: "handshake_failed", msg: msg}
	}
	b.proc = p
	return nil
}

func (b *bridge) spawn() (*bridgeProc, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
		return nil, err
	}
	cmd := exec.Command(b.python, b.script)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	if err := cmd.Start(); err != nil {
		for _, f := range []*os.File{inR, inW, outR, outW, errR, errW} {
			f.Close()
		}
		return nil, fmt.Errorf("cannot start %s: %w", b.python, err)
	}
	// The child holds its own copies of these ends.
	inR.Close()
	outW.Close()
	errW.Close()

	p := &bridgeProc{cmd: cmd, stdin: inW, stdout: outR, reader: bufio.NewReaderSize(outR, 64<<10), exited: make(chan struct{})}
	go p.drainStderr(errR)
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	return p, nil
}

func (p *bridgeProc) drainStderr(r *os.File) {
	defer r.Close()
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 4096), 1<<20)
	for sc.Scan() {
		p.stderrMu.Lock()
		if !p.handshaken {
			line := sc.Text()
			if len(line) > startupStderrLineMax {
				line = line[:startupStderrLineMax]
			}
			p.stderrTail = append(p.stderrTail, line)
			if len(p.stderrTail) > startupStderrLines {
				p.stderrTail = p.stderrTail[1:]
			}
		}
		p.stderrMu.Unlock()
	}
	// An over-long line stops the scanner: keep draining so the child never
	// blocks on a full stderr pipe.
	_, _ = io.Copy(io.Discard, r)
}

func (p *bridgeProc) stderrSnapshot() []string {
	// Give the drain goroutine a moment to collect the final lines of a
	// process that just exited.
	select {
	case <-p.exited:
	case <-time.After(200 * time.Millisecond):
	}
	time.Sleep(50 * time.Millisecond)
	p.stderrMu.Lock()
	defer p.stderrMu.Unlock()
	return append([]string(nil), p.stderrTail...)
}

func (p *bridgeProc) handshake(timeout time.Duration) error {
	_ = p.stdout.SetReadDeadline(time.Now().Add(timeout))
	line, err := readLine(p.reader, 4096)
	if err != nil {
		return fmt.Errorf("no handshake: %w", err)
	}
	var h bridgeHandshake
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil || h.Ready == nil || !*h.Ready || h.FormatVersion == nil {
		return errors.New("malformed handshake")
	}
	if *h.FormatVersion != bridgeProtocolVersion {
		return fmt.Errorf("unsupported bridge format_version %d (want %d)", *h.FormatVersion, bridgeProtocolVersion)
	}
	p.stderrMu.Lock()
	p.handshaken, p.stderrTail = true, nil
	p.stderrMu.Unlock()
	return nil
}

func (p *bridgeProc) kill() {
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	_ = p.stdin.Close()
	select {
	case <-p.exited:
	case <-time.After(5 * time.Second):
	}
	_ = p.stdout.Close()
}

// Close stops the process (worker shutdown).
func (b *bridge) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.proc != nil {
		b.proc.kill()
		b.proc = nil
	}
}

// Compute sends one window. On a transient failure the process is killed
// and restarted before returning (R5); if that restart fails the error is
// bridgeFatal.
func (b *bridge) Compute(baseline []byte, features map[string]*featureBuffer) (*computeResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.proc == nil {
		if err := b.restartLocked("not_running"); err != nil {
			return nil, err
		}
	}
	b.nextID++
	id := strconv.FormatUint(b.nextID, 10)
	res, err := b.roundTrip(id, baseline, features)
	if err == nil {
		return res, nil
	}
	be, _ := bridgeErrorOf(err)
	if be.kind == bridgeTransient {
		if rerr := b.restartLocked(be.errType); rerr != nil {
			return nil, rerr
		}
	}
	return nil, be
}

func (b *bridge) restartLocked(reason string) error {
	if b.proc != nil {
		b.proc.kill()
		b.proc = nil
	}
	if err := b.startLocked(); err != nil {
		return err
	}
	b.log.Warn("bridge restarted", "event", "bridge_restarted", "reason", reason, "pid", b.proc.cmd.Process.Pid)
	return nil
}

func transient(errType, msg string) error {
	return &bridgeError{kind: bridgeTransient, errType: errType, msg: msg}
}

func (b *bridge) roundTrip(id string, baseline []byte, features map[string]*featureBuffer) (*computeResult, error) {
	p := b.proc
	deadline := time.Now().Add(b.timeout)
	_ = p.stdin.SetWriteDeadline(deadline)
	_ = p.stdout.SetReadDeadline(deadline)

	w := bufio.NewWriterSize(p.stdin, 256<<10)
	if err := writeRequest(w, id, baseline, features); err != nil {
		return nil, classifyIOError("write", err)
	}
	if err := w.Flush(); err != nil {
		return nil, classifyIOError("write", err)
	}
	line, err := readLine(p.reader, maxBridgeResponseBytes)
	if err != nil {
		return nil, classifyIOError("read", err)
	}

	var resp bridgeResponse
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&resp); err != nil || resp.OK == nil {
		return nil, transient("malformed_response", "response is not a valid bridge response")
	}
	if dec.More() {
		return nil, transient("malformed_response", "trailing data after response")
	}
	if resp.ID != id {
		return nil, transient("malformed_response", "response id does not match request id")
	}
	if !*resp.OK {
		if resp.Error == nil || resp.Error.Type == "" || resp.Report != nil {
			return nil, transient("malformed_response", "error response without error")
		}
		switch resp.Error.Type {
		case "protocol_error", "internal_error":
			return nil, transient(resp.Error.Type, resp.Error.Message)
		}
		return nil, &bridgeError{kind: bridgeEngineError, errType: resp.Error.Type, msg: resp.Error.Message}
	}
	if resp.Report == nil || resp.Error != nil {
		return nil, transient("malformed_response", "success response without report")
	}
	return &computeResult{Report: *resp.Report, Excluded: resp.Excluded}, nil
}

func classifyIOError(op string, err error) error {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return transient("timeout", op+" timed out")
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return transient("eof", "bridge process closed its output")
	case errors.Is(err, errLineTooLong):
		return transient("malformed_response", "response line too long")
	}
	return transient("io_error", op+" failed: "+err.Error())
}

var errLineTooLong = errors.New("line too long")

// readLine reads one '\n'-terminated line incrementally (no fixed buffer),
// up to max bytes.
func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var out []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(out)+len(chunk) > max {
			return nil, errLineTooLong
		}
		out = append(out, chunk...)
		switch {
		case err == nil:
			return out, nil
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF) && len(out) > 0:
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

// writeRequest streams one request line. Feature order is sorted so the
// request is deterministic.
func writeRequest(w *bufio.Writer, id string, baseline []byte, features map[string]*featureBuffer) error {
	if !json.Valid(baseline) {
		return errors.New("baseline is not valid JSON")
	}
	buf := make([]byte, 0, 64)
	buf = append(buf, `{"id":`...)
	buf = appendJSONString(buf, id)
	buf = append(buf, `,"baseline":`...)
	if _, err := w.Write(buf); err != nil {
		return err
	}
	if _, err := w.Write(compactJSON(baseline)); err != nil {
		return err
	}
	if _, err := w.WriteString(`,"window":{`); err != nil {
		return err
	}
	names := make([]string, 0, len(features))
	for n := range features {
		names = append(names, n)
	}
	sort.Strings(names)
	for i, name := range names {
		fb := features[name]
		buf = buf[:0]
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = appendJSONString(buf, name)
		buf = append(buf, `:{"kind":"`...)
		buf = append(buf, fb.kind.String()...)
		buf = append(buf, `","values":[`...)
		if _, err := w.Write(buf); err != nil {
			return err
		}
		n := fb.len()
		for j := 0; j < n; j++ {
			buf = buf[:0]
			if j > 0 {
				buf = append(buf, ',')
			}
			switch fb.kind {
			case kindNumeric:
				buf = appendNumeric(buf, fb.nums[j])
			case kindCategorical:
				buf = appendJSONString(buf, fb.strs[j])
			case kindBoolean:
				buf = strconv.AppendBool(buf, fb.bools[j])
			}
			if _, err := w.Write(buf); err != nil {
				return err
			}
		}
		if _, err := w.WriteString("]}"); err != nil {
			return err
		}
	}
	_, err := w.WriteString("}}\n")
	return err
}

// compactJSON strips insignificant whitespace (the NDJSON line must not
// contain a newline). JSONB's text output has none, but be safe.
func compactJSON(raw []byte) []byte {
	if bytes.IndexByte(raw, '\n') < 0 && bytes.IndexByte(raw, '\r') < 0 {
		return raw
	}
	var b bytes.Buffer
	_ = json.Compact(&b, raw) // raw was validated by the caller
	return b.Bytes()
}

// appendNumeric writes a numeric window value. Finite values use the
// shortest representation that round-trips exactly,
// strconv.FormatFloat(v, 'g', -1, 64); when that form has no '.' or
// exponent (e.g. "1", "-0") ".0" is appended so it is a JSON float, which
// keeps the sign of -0 (Python would parse "-0" as the integer 0). NaN
// and ±Inf, which JSON cannot represent, are sent as the strings "NaN",
// "Infinity", "-Infinity".
func appendNumeric(buf []byte, v float64) []byte {
	switch {
	case math.IsNaN(v):
		return append(buf, `"NaN"`...)
	case math.IsInf(v, 1):
		return append(buf, `"Infinity"`...)
	case math.IsInf(v, -1):
		return append(buf, `"-Infinity"`...)
	}
	start := len(buf)
	buf = strconv.AppendFloat(buf, v, 'g', -1, 64)
	if bytes.IndexAny(buf[start:], ".e") < 0 {
		buf = append(buf, ".0"...)
	}
	return buf
}

func appendJSONString(buf []byte, s string) []byte {
	b, _ := json.Marshal(s) // strings always marshal
	return append(buf, b...)
}

func joinLines(lines []string) string {
	var b bytes.Buffer
	for i, l := range lines {
		if i > 0 {
			b.WriteString(" | ")
		}
		b.WriteString(l)
	}
	return b.String()
}
