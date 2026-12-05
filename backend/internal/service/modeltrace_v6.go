package service

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

// The hot-update and restore paths take JSON data, never executable code.
// The MIT-licensed scorer is part of the server, including on Windows.
//
//go:generate go run ./modeltrace/vendorcore
//go:embed modeltrace/fingerprint-core.js.gz
var modelTraceV6Core []byte

var modelTraceV6Program = sync.OnceValues(func() (*goja.Program, error) {
	r, err := gzip.NewReader(bytes.NewReader(modelTraceV6Core))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	source, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	// The reference is an ES module with named exports and no imports. Adapt
	// its binary decoder and single-packet entry point; leave all math and the
	// default accept/reject thresholds to the reference implementation.
	src := "const Buffer = {from: s => new Uint8Array(decodeBase64(s))};" +
		strings.ReplaceAll("\n"+string(source), "\nexport ", "\n") + `
;(function (json) {
	const bank = decodePortableBank(JSON.parse(json));
	return numbers => {
		const r = scoreV6PortablePacket([numbers], bank);
		return [r.decision, r.top_candidate, r.absolute_probability, r.predicted_source, r.reject_reason];
	};
})`
	return goja.Compile("modeltrace-v6.js", src, true)
})

// Each immutable bank snapshot owns the reference scorer and its decoded
// tensors. Goja runtimes are not goroutine-safe; never share one across banks.
type modelTraceV6Scorer struct {
	mu     sync.Mutex
	vm     *goja.Runtime
	score  goja.Callable
	models []string
}

func newModelTraceV6Scorer(portable json.RawMessage, models []modelTraceModel) (*modelTraceV6Scorer, error) {
	if len(portable) > 4<<20 {
		return nil, errors.New("ModelTrace V6 bank exceeds size limit")
	}
	var header struct {
		Schema  string   `json:"schema"`
		M       int      `json:"M"`
		Sources []string `json:"present_sources"`
	}
	if err := json.Unmarshal(portable, &header); err != nil {
		return nil, err
	}
	if header.Schema != modelTraceV6PortableSchema || header.M < 2 || header.M > 128 ||
		header.M != len(models) || header.M != len(header.Sources) {
		return nil, fmt.Errorf("unsupported ModelTrace V6 schema %q or invalid model count %d", header.Schema, header.M)
	}
	seen := make(map[string]bool, header.M)
	for i, m := range models {
		if m.ID == "" || seen[m.ID] || m.ID != header.Sources[i] {
			return nil, errors.New("invalid ModelTrace V6 model order")
		}
		seen[m.ID] = true
	}
	if err := validateModelTraceV6Tensors(portable); err != nil {
		return nil, err
	}
	program, err := modelTraceV6Program()
	if err != nil {
		return nil, err
	}
	vm := goja.New()
	if err := vm.Set("decodeBase64", func(s string) goja.ArrayBuffer {
		raw, err := base64.StdEncoding.Strict().DecodeString(s)
		if err != nil {
			panic(vm.NewTypeError("invalid base64 tensor"))
		}
		return vm.NewArrayBuffer(raw)
	}); err != nil {
		return nil, err
	}
	defer boundModelTraceV6Run(vm)()
	factoryValue, err := vm.RunProgram(program)
	if err != nil {
		return nil, err
	}
	factory, ok := goja.AssertFunction(factoryValue)
	if !ok {
		return nil, errors.New("invalid ModelTrace V6 scorer entry point")
	}
	value, err := factory(goja.Undefined(), vm.ToValue(string(portable)))
	if err != nil {
		return nil, fmt.Errorf("decode ModelTrace V6 tensors: %w", err)
	}
	score, ok := goja.AssertFunction(value)
	if !ok {
		return nil, errors.New("invalid ModelTrace V6 scorer entry point")
	}
	s := &modelTraceV6Scorer{vm: vm, score: score, models: header.Sources}
	// A bank is not eligible for publication until the same single-response
	// scorer used by diagnostics produces a finite accept or reject decision.
	probe := make([]int, 100)
	for i := range probe {
		probe[i] = i + 1
	}
	if _, err := s.runLocked(probe); err != nil {
		return nil, fmt.Errorf("preflight ModelTrace V6 bank: %w", err)
	}
	return s, nil
}

// Interrupt is thread-safe, but a timer from this call must not interrupt the
// next call on the same VM.
func boundModelTraceV6Run(vm *goja.Runtime) func() {
	done := make(chan struct{})
	timer := time.AfterFunc(25*time.Second, func() {
		vm.Interrupt("ModelTrace scoring time limit")
		close(done)
	})
	return func() {
		if !timer.Stop() {
			<-done
		}
		vm.ClearInterrupt()
	}
}

func (s *modelTraceV6Scorer) predict(numbers []int) (ModelTracePrediction, error) {
	// The normal challenge is ~300 numbers. Do not hand quadratic feature
	// extraction an unbounded response or silently score a truncated prefix.
	if len(numbers) > 2048 {
		return ModelTracePrediction{ParsedCount: len(numbers)}, errors.New("ModelTrace V6 sample exceeds scoring limit")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	defer boundModelTraceV6Run(s.vm)()
	return s.runLocked(numbers)
}

func (s *modelTraceV6Scorer) runLocked(numbers []int) (ModelTracePrediction, error) {
	p := ModelTracePrediction{ParsedCount: len(numbers)}
	v, err := s.score(goja.Undefined(), s.vm.ToValue(numbers))
	if err != nil {
		return p, fmt.Errorf("score ModelTrace V6: %w", err)
	}
	result := v.ToObject(s.vm)
	model := result.Get("1").String()
	prob := result.Get("2").ToFloat()
	if !slices.Contains(s.models, model) || math.IsNaN(prob) || prob < 0 || prob > 1 {
		return p, errors.New("invalid ModelTrace V6 score")
	}
	switch result.Get("0").String() {
	case "accept":
		if result.Get("3").String() != model || !goja.IsNull(result.Get("4")) {
			return p, errors.New("invalid ModelTrace V6 attribution")
		}
	case "reject":
		if !goja.IsNull(result.Get("3")) || goja.IsNull(result.Get("4")) || result.Get("4").String() == "" {
			return p, errors.New("invalid ModelTrace V6 rejection")
		}
		p.RejectReason = result.Get("4").String()
	default:
		return p, errors.New("unknown ModelTrace V6 decision")
	}
	p.Model, p.Probability = model, prob
	return p, nil
}
