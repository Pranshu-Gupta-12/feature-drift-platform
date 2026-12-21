package main

// Bridge tests run the REAL bridge/drift_bridge.py on a REAL Python 3.12+
// interpreter with the frozen drift_engine installed. The interpreter is
// STREAM_WORKER_TEST_PYTHON (default python3); the tests SKIP if it cannot
// import drift_engine. Failure-mode tests use small stand-in scripts.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const bridgeScriptPath = "bridge/drift_bridge.py"

func testPython(t *testing.T) string {
	t.Helper()
	py := os.Getenv("STREAM_WORKER_TEST_PYTHON")
	if py == "" {
		py = "python3"
	}
	path, err := exec.LookPath(py)
	if err != nil {
		t.Skipf("skipping: no Python interpreter %q", py)
	}
	out, err := exec.Command(path, "-c", "import sys, drift_engine; assert sys.version_info >= (3, 12); print('ok')").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Skipf("skipping: %s cannot import drift_engine on Python >= 3.12", path)
	}
	return path
}

func startTestBridge(t *testing.T, script string, timeout time.Duration) (*bridge, *logBuffer) {
	t.Helper()
	logs := &logBuffer{}
	b := newBridge(testPython(t), script, timeout, newTestLogger(logs))
	b.startTimeout = 20 * time.Second
	if err := b.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(b.Close)
	return b, logs
}

// fakeScript writes a stand-in bridge script.
func fakeScript(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "fake_bridge.py")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

const testBaselineJSON = `{"format_version":1,"features":{
 "age":{"feature_type":"numeric","bin_edges":[0,18,40,65],"counts":[2,30,40,25,3]},
 "income":{"feature_type":"numeric","bin_edges":[0.5,1000.25,50000],"counts":[1,10,7,2]},
 "country":{"feature_type":"categorical","counts":{"SE":40,"US":35,"IN":25}},
 "member":{"feature_type":"categorical","counts":{"true":60,"false":40}},
 "unused":{"feature_type":"numeric","bin_edges":[0,1],"counts":[0,1,0]}}}`

func numBuf(v ...float64) *featureBuffer { return &featureBuffer{kind: kindNumeric, nums: v} }
func catBuf(v ...string) *featureBuffer  { return &featureBuffer{kind: kindCategorical, strs: v} }
func boolBuf(v ...bool) *featureBuffer   { return &featureBuffer{kind: kindBoolean, bools: v} }
func compactBaseline(s string) []byte {
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		panic(err)
	}
	return b.Bytes()
}

func TestBridge_HandshakeAndCompute(t *testing.T) {
	b, logs := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	if len(logs.entries("bridge_started")) != 1 {
		t.Fatal("bridge_started not logged")
	}
	res, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{
		"age":     numBuf(5, 20, 30, 50, 70, 41),
		"country": catBuf("SE", "SE", "DE"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Report.Features) != 5 {
		t.Fatalf("features = %d, want one per baseline feature", len(res.Report.Features))
	}
	rows := rowsFromReport(res.Report)
	// age: psi+ks, country: chi_squared+js; income/member/unused insufficient → no rows.
	if len(rows) != 4 {
		t.Fatalf("rows = %+v", rows)
	}
	for _, r := range rows {
		if r.FeatureName == "age" && r.SampleCount != 6 || r.FeatureName == "country" && r.SampleCount != 3 {
			t.Fatalf("sample_count wrong: %+v", r)
		}
	}
}

// directCompute runs drift_engine.compute in a separate Python process on
// the same inputs, as the parity reference.
func directCompute(t *testing.T, baselineJSON string, window string) []byte {
	t.Helper()
	code := `
import json, sys
from drift_engine import BaselineStats, DetectorConfig, compute
baseline = json.loads(sys.argv[1])
window = json.loads(sys.argv[2], parse_constant=lambda c: float(c))
data = {}
for name, spec in window.items():
    vals = spec["values"]
    if spec["kind"] == "numeric":
        vals = [float(v) for v in vals]
    data[name] = vals
r = compute(data, BaselineStats.from_dict(baseline), DetectorConfig())
print(json.dumps(r.to_dict(), allow_nan=False))
`
	out, err := exec.Command(testPython(t), "-c", code, baselineJSON, window).Output()
	if err != nil {
		t.Fatalf("direct compute: %v", err)
	}
	return bytes.TrimSpace(out)
}

func TestBridge_ParityWithDirectCompute(t *testing.T) {
	b, _ := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	features := map[string]*featureBuffer{
		"age":     numBuf(1, 17.999, 18, 39.5, 40, 64.25, 65, 80, -3, 0.1, 1.0/3),
		"income":  numBuf(0.5, 999.75, 1000.25, 123456.789, 2e5, math.NaN(), math.Inf(1), math.Inf(-1)),
		"country": catBuf("SE", "US", "US", "IN", "FR", "日本"),
		"member":  boolBuf(true, true, false),
	}
	res, err := b.Compute(compactBaseline(testBaselineJSON), features)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(res.Report)
	if err != nil {
		t.Fatal(err)
	}
	window := `{"age":{"kind":"numeric","values":[1,17.999,18,39.5,40,64.25,65,80,-3,0.1,0.3333333333333333]},
"income":{"kind":"numeric","values":[0.5,999.75,1000.25,123456.789,2e5,NaN,Infinity,-Infinity]},
"country":{"kind":"categorical","values":["SE","US","US","IN","FR","日本"]},
"member":{"kind":"boolean","values":[true,true,false]}}`
	want := directCompute(t, testBaselineJSON, window)
	// Normalize both through the same Go types.
	var w bridgeReport
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatal(err)
	}
	wantN, _ := json.Marshal(w)
	if !bytes.Equal(got, wantN) {
		t.Fatalf("bridge report differs from direct compute:\n bridge %s\n direct %s", got, wantN)
	}
	for _, f := range res.Report.Features {
		if f.Name == "income" && (f.InvalidCount != 1 || f.WindowCount != 7) {
			t.Fatalf("NaN must be invalid, ±Inf usable: %+v", f)
		}
	}
}

// TestBridge_FloatRoundTrip checks that every value the Go side writes is
// decoded by the bridge's own decoder to the bit-identical float64.
func TestBridge_FloatRoundTrip(t *testing.T) {
	py := testPython(t)
	values := []float64{
		0, math.Copysign(0, -1), 1, -1, 0.1, 1.0 / 3, math.Pi, 123456.789,
		math.Pow(2, 53) + 2, 1e21, 5e-324, 2.2250738585072014e-308,
		math.MaxFloat64, -math.MaxFloat64, math.NaN(), math.Inf(1), math.Inf(-1),
	}
	var buf bytes.Buffer
	w := newBufWriter(&buf)
	if err := writeRequest(w, "1", []byte(`{}`), map[string]*featureBuffer{"x": numBuf(values...)}); err != nil {
		t.Fatal(err)
	}
	_ = w.Flush()
	code := `
import struct, sys
sys.path.insert(0, sys.argv[1])
import drift_bridge
req = drift_bridge.parse_request(drift_bridge.load_json(sys.stdin.buffer.read()))
kind, vals = req["window"]["x"]
assert kind == "numeric"
assert all(type(v) is float for v in vals)
print(" ".join(str(struct.unpack("<Q", struct.pack("<d", v))[0]) for v in vals))
`
	cmd := exec.Command(py, "-I", "-B", "-c", code, "bridge")
	cmd.Stdin = &buf
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("python decode: %v", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) != len(values) {
		t.Fatalf("got %d values", len(fields))
	}
	for i, v := range values {
		want := fmt.Sprint(math.Float64bits(v))
		if math.IsNaN(v) {
			// Any NaN payload is acceptable; Python yields the canonical quiet NaN.
			var bits uint64
			fmt.Sscan(fields[i], &bits)
			if !math.IsNaN(math.Float64frombits(bits)) {
				t.Errorf("value %d: NaN did not round-trip", i)
			}
			continue
		}
		if fields[i] != want {
			t.Errorf("value %d (%v): bits %s, want %s", i, v, fields[i], want)
		}
	}
}

func TestBridge_NumericTokenFormatting(t *testing.T) {
	cases := map[float64]string{
		0: "0.0", 1: "1.0", -1: "-1.0", 0.1: "0.1", 1e21: "1e+21", 5e-324: "5e-324",
		math.Pow(2, 53) + 2: "9.007199254740994e+15", 123456.789: "123456.789",
	}
	for v, want := range cases {
		if got := string(appendNumeric(nil, v)); got != want {
			t.Errorf("appendNumeric(%v) = %s, want %s", v, got, want)
		}
	}
	if got := string(appendNumeric(nil, math.Copysign(0, -1))); got != "-0.0" {
		t.Errorf("-0 = %s", got)
	}
	for v, want := range map[float64]string{math.NaN(): `"NaN"`, math.Inf(1): `"Infinity"`, math.Inf(-1): `"-Infinity"`} {
		if got := string(appendNumeric(nil, v)); got != want {
			t.Errorf("appendNumeric(%v) = %s, want %s", v, got, want)
		}
	}
}

func TestBridge_BaselineIntegersPreserved(t *testing.T) {
	b, _ := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	// Integer counts are accepted (they stay ints), so the request succeeds.
	if _, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{"age": numBuf(1)}); err != nil {
		t.Fatalf("integer baseline rejected: %v", err)
	}
	// A float count is NOT coerced to int: the engine rejects it.
	bad := `{"format_version":1,"features":{"age":{"feature_type":"numeric","bin_edges":[0,1],"counts":[0,1.0,0]}}}`
	_, err := b.Compute([]byte(bad), map[string]*featureBuffer{"age": numBuf(1)})
	be, ok := bridgeErrorOf(err)
	if !ok || be.kind != bridgeEngineError || be.errType != "InvalidBaselineError" {
		t.Fatalf("err = %v", err)
	}
	// format_version 1.0 (a float) is rejected too.
	_, err = b.Compute([]byte(`{"format_version":1.0,"features":{}}`), map[string]*featureBuffer{})
	if be, ok := bridgeErrorOf(err); !ok || be.kind != bridgeEngineError {
		t.Fatalf("err = %v", err)
	}
}

func TestBridge_Exclusions(t *testing.T) {
	b, _ := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	res, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{
		"age":      numBuf(20),
		"brandnew": numBuf(1),     // not in baseline
		"country":  numBuf(3),     // numeric vs categorical baseline
		"income":   catBuf("x"),   // categorical vs numeric baseline
		"unused":   boolBuf(true), // boolean vs numeric baseline
		"member":   boolBuf(true), // boolean vs categorical baseline: OK
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range res.Excluded {
		got[e.Feature] = e.Reason
	}
	want := map[string]string{"brandnew": "no_baseline_feature", "country": "type_mismatch", "income": "type_mismatch", "unused": "type_mismatch"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("excluded = %v, want %v", got, want)
	}
	for _, f := range res.Report.Features {
		if f.Name == "member" && f.WindowCount != 1 {
			t.Fatalf("member not computed: %+v", f)
		}
		if f.Name == "country" && f.WindowCount != 0 {
			t.Fatalf("excluded feature computed: %+v", f)
		}
	}
}

func TestBridge_EngineErrorsArePermanentAndKeepProcess(t *testing.T) {
	b, logs := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	pid := b.proc.cmd.Process.Pid
	cases := map[string]string{
		`{"format_version":2,"features":{}}`: "InvalidBaselineError",
		`{"format_version":1,"features":{"a":{"feature_type":"numeric","bin_edges":[1,0],"counts":[0,1,0]}}}`:     "InvalidBaselineError",
		`{"format_version":1,"features":{"a":{"feature_type":"numeric","bin_edges":[0,1],"counts":[0,1e400,0]}}}`: "InvalidBaselineError",
		`[]`: "InvalidBaselineError",
	}
	for baseline, wantType := range cases {
		_, err := b.Compute([]byte(baseline), map[string]*featureBuffer{"a": numBuf(1)})
		be, ok := bridgeErrorOf(err)
		if !ok || be.kind != bridgeEngineError || be.errType != wantType {
			t.Errorf("baseline %s: err = %v, want engine %s", baseline, err, wantType)
		}
	}
	if b.proc.cmd.Process.Pid != pid || len(logs.entries("bridge_restarted")) != 0 {
		t.Fatal("engine errors must not restart the bridge")
	}
}

func TestBridge_ErrorMessagesNeverContainValues(t *testing.T) {
	b, _ := startTestBridge(t, bridgeScriptPath, 30*time.Second)
	secret := "SECRET-CATEGORY-VALUE"
	// Too many categories for the engine's cap → InputLimitError, with a value list in the window.
	vals := make([]string, 10_001)
	for i := range vals {
		vals[i] = fmt.Sprintf("%s-%d", secret, i)
	}
	_, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{"country": catBuf(vals...)})
	be, ok := bridgeErrorOf(err)
	if !ok || be.kind != bridgeEngineError || be.errType != "InputLimitError" {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks values: %v", err)
	}
}

const handshakeLine = `print('{"ready": true, "format_version": 1}', flush=True)`

func TestBridge_TransientFailuresRestartTheProcess(t *testing.T) {
	cases := map[string]struct {
		body    string
		errType string
	}{
		"timeout":           {handshakeLine + "\nimport sys, time\nsys.stdin.readline()\ntime.sleep(60)\n", "timeout"},
		"crash":             {handshakeLine + "\nimport sys, os\nsys.stdin.readline()\nos._exit(3)\n", "eof"},
		"partial line":      {handshakeLine + "\nimport sys, os\nsys.stdin.readline()\nsys.stdout.write('{\"id\"')\nsys.stdout.flush()\nos._exit(3)\n", "eof"},
		"malformed":         {handshakeLine + "\nimport sys\nfor l in sys.stdin:\n    print('not json', flush=True)\n", "malformed_response"},
		"wrong id":          {handshakeLine + "\nimport sys\nfor l in sys.stdin:\n    print('{\"id\":\"999\",\"ok\":true,\"report\":{\"features\":[]},\"excluded\":[]}', flush=True)\n", "malformed_response"},
		"unknown field":     {handshakeLine + "\nimport sys, json\nfor l in sys.stdin:\n    i=json.loads(l)['id']\n    print(json.dumps({'id':i,'ok':True,'report':{'features':[]},'excluded':[],'values':[1]}), flush=True)\n", "malformed_response"},
		"protocol error":    {handshakeLine + "\nimport sys, json\nfor l in sys.stdin:\n    i=json.loads(l)['id']\n    print(json.dumps({'id':i,'ok':False,'error':{'type':'protocol_error','message':'x'}}), flush=True)\n", "protocol_error"},
		"internal error":    {handshakeLine + "\nimport sys, json\nfor l in sys.stdin:\n    i=json.loads(l)['id']\n    print(json.dumps({'id':i,'ok':False,'error':{'type':'internal_error','message':'MemoryError'}}), flush=True)\n", "internal_error"},
		"ok without report": {handshakeLine + "\nimport sys, json\nfor l in sys.stdin:\n    i=json.loads(l)['id']\n    print(json.dumps({'id':i,'ok':True}), flush=True)\n", "malformed_response"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b, logs := startTestBridge(t, fakeScript(t, tc.body), 2*time.Second)
			pid := b.proc.cmd.Process.Pid
			_, err := b.Compute([]byte(`{}`), map[string]*featureBuffer{"a": numBuf(1)})
			be, ok := bridgeErrorOf(err)
			if !ok || be.kind != bridgeTransient || be.errType != tc.errType {
				t.Fatalf("err = %v, want transient %s", err, tc.errType)
			}
			if b.proc == nil || b.proc.cmd.Process.Pid == pid {
				t.Fatal("process not restarted")
			}
			if r := logs.entries("bridge_restarted"); len(r) != 1 || r[0]["reason"] != tc.errType {
				t.Fatalf("bridge_restarted = %v", r)
			}
		})
	}
}

func TestBridge_RecoversAfterCrash(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "crashed")
	// Crash on the first request only; afterwards behave like the real bridge.
	body := fmt.Sprintf(`import os, runpy, sys
marker = %q
if not os.path.exists(marker):
    print('{"ready": true, "format_version": 1}', flush=True)
    sys.stdin.readline()
    open(marker, "w").close()
    os._exit(9)
sys.argv = [%q]
runpy.run_path(%q, run_name="__main__")
`, marker, bridgeScriptPath, mustAbs(t, bridgeScriptPath))
	b, _ := startTestBridge(t, fakeScript(t, body), 30*time.Second)
	_, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{"age": numBuf(1)})
	if be, ok := bridgeErrorOf(err); !ok || be.kind != bridgeTransient {
		t.Fatalf("first call: %v", err)
	}
	res, err := b.Compute(compactBaseline(testBaselineJSON), map[string]*featureBuffer{"age": numBuf(1)})
	if err != nil || len(rowsFromReport(res.Report)) != 2 {
		t.Fatalf("after restart: %v %+v", err, res)
	}
}

func mustAbs(t *testing.T, p string) string {
	t.Helper()
	a, err := filepath.Abs(p)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestBridge_FatalHandshake(t *testing.T) {
	py := testPython(t)
	cases := map[string]string{
		"exits immediately":   "import sys\nsys.stderr.write('ImportError: no module named drift_engine\\n')\nsys.exit(1)\n",
		"wrong handshake":     "print('{\"ready\": false, \"format_version\": 1}', flush=True)\nimport time\ntime.sleep(5)\n",
		"wrong version":       "print('{\"ready\": true, \"format_version\": 2}', flush=True)\nimport time\ntime.sleep(5)\n",
		"garbage":             "print('hello', flush=True)\nimport time\ntime.sleep(5)\n",
		"silent past timeout": "import time\ntime.sleep(10)\n",
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			b := newBridge(py, fakeScript(t, body), time.Second, newTestLogger(io.Discard))
			b.startTimeout = 2 * time.Second
			err := b.Start()
			be, ok := bridgeErrorOf(err)
			if !ok || be.kind != bridgeFatal {
				t.Fatalf("err = %v, want fatal", err)
			}
			if name == "exits immediately" && !strings.Contains(err.Error(), "ImportError") {
				t.Fatalf("start-up stderr not reported: %v", err)
			}
		})
	}
	t.Run("missing interpreter", func(t *testing.T) {
		b := newBridge("/nonexistent/python", bridgeScriptPath, time.Second, newTestLogger(io.Discard))
		if be, ok := bridgeErrorOf(b.Start()); !ok || be.kind != bridgeFatal {
			t.Fatal("want fatal")
		}
	})
	t.Run("restart handshake failure is fatal", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "started")
		body := fmt.Sprintf(`import os, sys
marker = %q
if os.path.exists(marker):
    sys.exit(1)
open(marker, "w").close()
print('{"ready": true, "format_version": 1}', flush=True)
sys.stdin.readline()
os._exit(2)
`, marker)
		b := newBridge(py, fakeScript(t, body), 2*time.Second, newTestLogger(io.Discard))
		b.startTimeout = 2 * time.Second
		if err := b.Start(); err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		_, err := b.Compute([]byte(`{}`), map[string]*featureBuffer{"a": numBuf(1)})
		if be, ok := bridgeErrorOf(err); !ok || be.kind != bridgeFatal {
			t.Fatalf("err = %v, want fatal", err)
		}
	})
}

func TestBridge_RequestIsOneLineWithSortedFeatures(t *testing.T) {
	var buf bytes.Buffer
	w := newBufWriter(&buf)
	err := writeRequest(w, "7", []byte("{\n \"a\": 1\n}"), map[string]*featureBuffer{
		"b": catBuf("x\ny", `q"`), "a": boolBuf(true, false), "c": numBuf(1.5),
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = w.Flush()
	want := `{"id":"7","baseline":{"a":1},"window":{"a":{"kind":"boolean","values":[true,false]},"b":{"kind":"categorical","values":["x\ny","q\""]},"c":{"kind":"numeric","values":[1.5]}}}` + "\n"
	if buf.String() != want {
		t.Fatalf("request = %q\nwant      %q", buf.String(), want)
	}
	if strings.Count(buf.String(), "\n") != 1 {
		t.Fatal("request must be exactly one line")
	}
}

func newBufWriter(w io.Writer) *bufio.Writer { return bufio.NewWriter(w) }
