// Package schemas checks that the messages shown to people are valid.
package schemas

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

var streams = []string{"trade_signal_raw", "trade_signal", "trade_fills", "trade_errors", "trade_decisions"}

func load(t *testing.T) map[string]*jsonschema.Schema {
	t.Helper()
	out := map[string]*jsonschema.Schema{}
	for _, name := range streams {
		s, err := jsonschema.NewCompiler().Compile("v1/" + name + ".schema.json")
		if err != nil {
			t.Fatal(err)
		}
		out[name] = s
	}
	out["trade_reject"] = out["trade_decisions"]
	return out
}

func check(s *jsonschema.Schema, message string) error {
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(message))
	if err != nil {
		return err
	}
	return s.Validate(v)
}

// Files are named <stream>.<what it shows>.json
func TestExamples(t *testing.T) {
	schemas := load(t)
	files, _ := filepath.Glob("examples/*.json")
	seen := map[string]bool{}
	for _, f := range files {
		name, _, _ := strings.Cut(filepath.Base(f), ".")
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if schemas[name] == nil {
			t.Fatalf("%s: no schema called %s", f, name)
		}
		if err := check(schemas[name], string(data)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
		seen[name] = true
	}
	for _, name := range streams {
		if !seen[name] {
			t.Errorf("no example of %s", name)
		}
	}
}

// A schema that accepts anything would pass every other test.
func TestWrongMessagesAreRefused(t *testing.T) {
	const mint = "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm"
	schemas := load(t)
	for _, c := range [][2]string{
		{"trade_signal_raw", `{"source":"x"}`},
		{"trade_signal_raw", `{"mint":"0x1234"}`},
		{"trade_signal", `{"action":"SELL","mint":"` + mint + `"}`},
		{"trade_signal", `{"action":"SELL","mint":"` + mint + `","amount":"0"}`},
		{"trade_signal", `{"action":"SELL","mint":"` + mint + `","amount":5}`},
		{"trade_signal", `{"action":"HODL","mint":"` + mint + `"}`},
		{"trade_fills", `{"action":"BUY","mint":"` + mint + `"}`},
		{"trade_errors", `{"action":"BUY","mint":"` + mint + `","stage":"luck","error":"","ts":1}`},
		{"trade_decisions", `{"mint":"` + mint + `","pass":"yes","score":1,"blocked_by":[],"flags":[],"reasons":[],"metrics":{}}`},
		{"trade_decisions", `{"mint":"` + mint + `","pass":true,"score":1,"blocked_by":[],"flags":[{"code":"x","severity":"bad","message":""}],"reasons":[],"metrics":{}}`},
	} {
		if err := check(schemas[c[0]], c[1]); err == nil {
			t.Errorf("%s accepted %s", c[0], c[1])
		}
	}
}

func TestReadmeMessages(t *testing.T) {
	schemas := load(t)
	data, err := os.ReadFile("../README.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(data), "## 📨 Message contracts")
	section, _, _ = strings.Cut(section, "\n## ")
	blocks := regexp.MustCompile("(?s)<summary><b><code>(\\w+)</code>.*?```jsonc?\\n(.*?)```").FindAllStringSubmatch(section, -1)
	if len(blocks) != len(streams) {
		t.Fatalf("%d messages in the README, want %d", len(blocks), len(streams))
	}
	placeholder := regexp.MustCompile(`<[A-Z_]+>`)
	comment := regexp.MustCompile(`(?m)^\s*//.*$`)
	for _, b := range blocks {
		text := comment.ReplaceAllString(b[2], "")
		text = placeholder.ReplaceAllString(text, "EKpQGSJtjMFqKZ9KQanSqYXRcF8fBopzLHYxdM65zcjm")
		// a block can show several messages, apart by an empty line
		for _, message := range regexp.MustCompile(`\n\s*\n`).Split(strings.TrimSpace(text), -1) {
			if message = strings.TrimSpace(message); message == "" {
				continue
			}
			if err := check(schemas[b[1]], message); err != nil {
				t.Errorf("README, %s: %v\n%s", b[1], err, message)
			}
		}
	}
}

// Runs the demo script with a redis-cli that only prints what it is asked.
func TestDemoMessages(t *testing.T) {
	schemas := load(t)
	stub := filepath.Join(t.TempDir(), "redis-cli")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nif [ \"$1\" = XADD ]; then printf '%s\\t%s\\n' \"$2\" \"$5\" >> \"$OUT\"; fi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	cmd := exec.Command("bash", "../scripts/demo-events.sh")
	cmd.Env = append(os.Environ(), "REDIS_CLI="+stub, "OUT="+out)
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, msg)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(data), []byte("\n"))
	if len(lines) < 5 {
		t.Fatalf("only %d messages", len(lines))
	}
	for _, line := range lines {
		stream, message, _ := strings.Cut(string(line), "\t")
		if schemas[stream] == nil {
			t.Errorf("no schema for %s", stream)
		} else if err := check(schemas[stream], message); err != nil {
			t.Errorf("demo, %s: %v\n%s", stream, err, fmt.Sprint(message))
		}
	}
}
