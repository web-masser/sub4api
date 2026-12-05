package service

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// Matrix dimensions control typed-array allocations in the portable decoder.
// Reject impossible sizes before invoking it, not after the VM has allocated.
func validateModelTraceV6Tensors(raw json.RawMessage) error {
	var portable map[string]any
	if err := json.Unmarshal(raw, &portable); err != nil {
		return err
	}
	for key, count := range map[string]int{"pvs": 5, "vmfs": 6} {
		blocks, ok := portable[key].([]any)
		if !ok || len(blocks) != count {
			return fmt.Errorf("invalid ModelTrace V6 %s blocks", key)
		}
	}
	// These lengths determine feature extraction even when the JS decoder
	// would otherwise treat a missing field as a zero-length vector.
	for field, length := range map[string]int{
		"ar_b0": 355, "ar_a0": 20, "hazard": 355, "rv_shared": 355,
		"theta_1": 13, "theta_3": 13,
	} {
		v := portable[field]
		width := 8
		if compact, ok := v.(map[string]any); ok {
			v, width = compact["f32"], 4
		}
		if !modelTraceV6PackedSize(v, length*width) {
			return fmt.Errorf("invalid ModelTrace V6 %s tensor length", field)
		}
	}
	for _, key := range []string{"tau_1", "tau_3"} {
		tau, ok := portable[key].(float64)
		if !ok || !(tau > 0) {
			return fmt.Errorf("invalid ModelTrace V6 temperature %s", key)
		}
	}
	var walk func(any, int) error
	walk = func(value any, depth int) error {
		if depth > 16 {
			return errors.New("invalid ModelTrace V6 tensor nesting")
		}
		switch obj := value.(type) {
		case []any:
			for _, child := range obj {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		case map[string]any:
			if shape, present := obj["shape"]; present {
				dims, ok := shape.([]any)
				if !ok || len(dims) != 2 {
					return errors.New("invalid ModelTrace V6 matrix shape")
				}
				rows, rOK := modelTraceV6Dimension(dims[0])
				cols, cOK := modelTraceV6Dimension(dims[1])
				bits := 16
				if bitsValue, ok := obj["bits"]; ok {
					bits, _ = modelTraceV6Dimension(bitsValue)
				}
				if !rOK || !cOK || (bits != 8 && bits != 16) ||
					!modelTraceV6PackedSize(obj["data"], rows*cols*(bits/8)) ||
					!modelTraceV6PackedSize(obj["scales"], rows*4) {
					return errors.New("invalid ModelTrace V6 packed matrix")
				}
			}
			for key, child := range obj {
				// r1/r3 in pairwise blocks are floating-point coefficients,
				// not allocation sizes.
				switch key {
				case "r", "rc", "n_lm":
					if _, ok := modelTraceV6Dimension(child); !ok {
						return fmt.Errorf("invalid ModelTrace V6 dimension %s", key)
					}
				}
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(portable, 0)
}

func modelTraceV6Dimension(value any) (int, bool) {
	n, ok := value.(float64)
	if !ok || n < 0 || n > 8192 || n != math.Trunc(n) {
		return 0, false
	}
	return int(n), true
}

func modelTraceV6PackedSize(value any, size int) bool {
	s, ok := value.(string)
	if !ok || len(s) != base64.StdEncoding.EncodedLen(size) {
		return false
	}
	b, err := base64.StdEncoding.Strict().DecodeString(s)
	return err == nil && len(b) == size
}
