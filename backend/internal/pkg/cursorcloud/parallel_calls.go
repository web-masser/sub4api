package cursorcloud

import (
	"crypto/rand"
	"strconv"
	"strings"
)

// ParallelCallPrefix marks just one HTTP response, not an entire SDK run.
// Each call still gets its own independent random ID. The shared part is
// only a parsing hint, never a substitute for the full checkpoint digest.
func ParallelCallPrefix(issuer string, count int) string {
	return "call_ci_" + issuer + "_p" + strconv.Itoa(count) + "_" + rand.Text()[:12] + "_"
}

// ParallelCallGroup returns the prefix and advertised width of a marked
// batch. Legacy and single-call IDs have no group. Never allocate using
// the width: the client controls the incoming IDs.
func ParallelCallGroup(id string) (string, int) {
	rest, ok := strings.CutPrefix(id, "call_ci_")
	if !ok {
		return "", 0
	}
	issuer, rest, ok := strings.Cut(rest, "_p")
	if !ok || len(issuer) != 8 {
		return "", 0
	}
	width, rest, ok := strings.Cut(rest, "_")
	if !ok {
		return "", 0
	}
	tag, suffix, ok := strings.Cut(rest, "_")
	n, err := strconv.Atoi(width)
	if !ok || len(tag) != 12 || len(suffix) != 26 || err != nil || n < 2 || strconv.Itoa(n) != width {
		return "", 0
	}
	return id[:len(id)-len(suffix)], n
}
