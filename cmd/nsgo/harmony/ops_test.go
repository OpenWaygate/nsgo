package harmony_test

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	goWriteOp = regexp.MustCompile(`\.op\("([a-z]+)"`)
	hostReads = regexp.MustCompile(`code === '([a-z]+)'`)
)

// TestOpsMatchHost checks that every operation the Go renderer writes has a
// branch the ArkTS host reads. A name the host does not know is dropped
// silently, so a new element's view goes missing with no error anywhere.
func TestOpsMatchHost(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	written := names(t, filepath.Join(root, "internal", "platform", "harmonyos", "mount.go"), goWriteOp)
	read := names(t, filepath.Join(root, "cmd", "nsgo", "harmony", "templates", "entry", "src", "main", "ets", "pages", "Index.ets"), hostReads)
	if len(written) == 0 || len(read) == 0 {
		t.Fatalf("found %d operations and %d branches: the patterns no longer match", len(written), len(read))
	}
	var missing []string
	for op := range written {
		if !read[op] {
			missing = append(missing, op)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		t.Errorf("operations the host does not read: %s", strings.Join(missing, ", "))
	}
}

// TestHostReadsNothingTheRendererNeverWrites checks the other way: a branch
// for an operation Go never writes is dead code in the host.
func TestHostReadsNothingTheRendererNeverWrites(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	written := names(t, filepath.Join(root, "internal", "platform", "harmonyos", "mount.go"), goWriteOp)
	read := names(t, filepath.Join(root, "cmd", "nsgo", "harmony", "templates", "entry", "src", "main", "ets", "pages", "Index.ets"), hostReads)
	var dead []string
	for op := range read {
		if !written[op] {
			dead = append(dead, op)
		}
	}
	if len(dead) > 0 {
		slices.Sort(dead)
		t.Errorf("branches for operations the renderer never writes: %s", strings.Join(dead, ", "))
	}
}

// TestHostAppliesAccessibilityAttributes checks that Index.ets wires the
// accessibility fields sent by vp and al onto ArkUI's FrameNode attributes.
func TestHostAppliesAccessibilityAttributes(t *testing.T) {
	path := filepath.Join("..", "..", "..", "cmd", "nsgo", "harmony", "templates", "entry", "src", "main", "ets", "pages", "Index.ets")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	src := string(data)
	for _, want := range []string{
		"c.accessibilityText(v.label)",
		"c.accessibilityDescription(v.accDesc)",
		"c.accessibilityLevel(v.accLevel)",
		"c.accessibilityGroup(v.accGroup)",
		"c.enabled(enabled)",
		".enabled(!(v.disabled || v.propDisabled))",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("Index.ets missing %q", want)
		}
	}
}

func names(t *testing.T, path string, re *regexp.Regexp) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(string(data), -1) {
		out[m[1]] = true
	}
	return out
}

// TestCanvasOpKeysMatchHost checks that every key internal/platform/harmonyos writes into a canvas op is a field of Index.ets's CanvasOp, which the host reads: a key it does not declare, such as an image's sampling, is never applied.
func TestCanvasOpKeysMatchHost(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	goSrc, err := os.ReadFile(filepath.Join(root, "internal", "platform", "harmonyos", "canvas.go"))
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.ReadFile(filepath.Join(root, "cmd", "nsgo", "harmony", "templates", "entry", "src", "main", "ets", "pages", "Index.ets"))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(goSrc), "type canvasOp struct {")
	if start < 0 {
		t.Fatal("canvasOp not found: the pattern no longer matches")
	}
	end := strings.Index(string(goSrc)[start:], "\n}")
	iface := regexp.MustCompile(`(?s)interface CanvasOp \{(.*?)\n\}`).FindStringSubmatch(string(host))
	if end < 0 || iface == nil {
		t.Fatal("canvasOp or CanvasOp not found: the patterns no longer match")
	}
	keys := regexp.MustCompile(`json:"([a-z0-9]+)`).FindAllStringSubmatch(string(goSrc)[start:start+end], -1)
	if len(keys) == 0 {
		t.Fatal("canvasOp has no keys: the pattern no longer matches")
	}
	for _, k := range keys {
		if !regexp.MustCompile(`(?m)^\s*` + k[1] + `\??:`).MatchString(iface[1]) {
			t.Errorf("CanvasOp does not declare %q", k[1])
		}
	}
}
