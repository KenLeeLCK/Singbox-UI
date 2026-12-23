package core

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const compactCandidate = `{"log":{"level":"debug"},"future":{"large":9007199254740993123456789,"decimal":1.234567890123456789,"exponent":1e+100,"negative":-0,"text":"香港 😀 <>& \\ path","escaped":"\u0061","items":[{"enabled":true},null,[3,2,1]]}}`
const readableCandidate = `{
  "log": {
    "level": "debug"
  },
  "future": {
    "large": 9007199254740993123456789,
    "decimal": 1.234567890123456789,
    "exponent": 1e+100,
    "negative": -0,
    "text": "香港 😀 <>& \\ path",
    "escaped": "\u0061",
    "items": [
      {
        "enabled": true
      },
      null,
      [
        3,
        2,
        1
      ]
    ]
  }
}
`

func TestFormatConfigLosslessAndIdempotent(t *testing.T) {
	for _, raw := range []string{compactCandidate, readableCandidate, " \n\t" + compactCandidate + " \r\n\n\t"} {
		got, err := formatConfig([]byte(raw))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != readableCandidate {
			t.Fatalf("unexpected formatting: %s", got)
		}
		// Compare JSON tokens directly, including exact number/string representations.
		var before, after bytes.Buffer
		if err := json.Compact(&before, []byte(raw)); err != nil {
			t.Fatal(err)
		}
		if err := json.Compact(&after, got); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before.Bytes(), after.Bytes()) {
			t.Fatal("JSON tokens changed")
		}
		again, err := formatConfig(got)
		if err != nil || !bytes.Equal(got, again) {
			t.Fatal("formatting is not idempotent", err)
		}
		if !bytes.HasSuffix(got, []byte("}\n")) {
			t.Fatal("expected exactly one trailing newline")
		}
	}
	for _, raw := range [][]byte{[]byte(`{"bad":}`), []byte("{\"bad\":\"\xff\"}")} {
		if _, err := formatConfig(raw); err == nil {
			t.Fatal("invalid JSON/UTF-8 accepted")
		}
	}
}

// All service actions resolve to this isolated double, never host systemd.
func formattingEngine(t *testing.T, directory bool) (*Engine, string) {
	t.Helper()
	d := t.TempDir()
	writeFixture(t, filepath.Join(d, "systemctl"), []byte(`#!/bin/sh
printf '%s\n' "$1" >> "$FORMAT_SERVICE_LOG"
if [ "$1" = restart ] && [ -f "$FORMAT_FAIL" ]; then rm "$FORMAT_FAIL"; exit 1; fi
exit 0
`), 0700)
	checker := filepath.Join(d, "checker")
	writeFixture(t, checker, []byte(`#!/bin/sh
set -eu
printf '%s\n' "$@" > "$FORMAT_ARGS"
case "$2" in
 -c) candidate="$3";;
 -C) set -- "$3"/*.json; candidate="$1";;
 *) exit 1;;
esac
cp "$candidate" "$FORMAT_VALIDATED"
if [ -n "${FORMAT_EXTERNAL_CHANGE:-}" ]; then printf '{"log":{"level":"error"}}' > "$FORMAT_EXTERNAL_CHANGE"; fi
if [ -f "$FORMAT_REJECT" ]; then exit 1; fi
`), 0700)
	t.Setenv("PATH", d+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, item := range []string{"SERVICE_LOG", "ARGS", "VALIDATED", "FAIL", "REJECT"} {
		t.Setenv("FORMAT_"+item, filepath.Join(d, item))
	}
	p := filepath.Join(d, "config.json")
	writeFixture(t, p, []byte(" { \"log\": {\"level\": \"info\"} }\r\n\n"), 0640)
	e, err := New(Options{StateDir: filepath.Join(d, "state"), Config: p, Binary: checker, WorkingDir: d, configDirectory: directory})
	if err != nil {
		t.Fatal(err)
	}
	return e, d
}
func writeFixture(t *testing.T, path string, b []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
}
func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
func saveFixture(t *testing.T, e *Engine, raw []byte) {
	t.Helper()
	s, err := e.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err = e.Save(Draft{Config: raw, BaseHash: s.Hash}); err != nil {
		t.Fatal(err)
	}
}
func assertMetadata(t *testing.T, before os.FileInfo, path string) {
	t.Helper()
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	a, b := before.Sys().(*syscall.Stat_t), after.Sys().(*syscall.Stat_t)
	if before.Mode() != after.Mode() || a.Uid != b.Uid || a.Gid != b.Gid {
		t.Fatal("permissions or ownership changed")
	}
}

func TestApplyFormatsExactValidatedBytes(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "file"
		if directory {
			name = "directory"
		}
		t.Run(name, func(t *testing.T) {
			e, d := formattingEngine(t, directory)
			original := readFixture(t, e.Config)
			info, err := os.Stat(e.Config)
			if err != nil {
				t.Fatal(err)
			}
			saveFixture(t, e, []byte(compactCandidate))
			if !bytes.Equal(readFixture(t, e.Config), original) {
				t.Fatal("snapshot/save rewrote live file")
			}
			if err = e.Validate(); err != nil {
				t.Fatal(err)
			}
			validated := readFixture(t, filepath.Join(d, "VALIDATED"))
			// Draft envelope encoding may escape HTML, but must preserve every value.
			expected := strings.NewReplacer("<", `\u003c`, ">", `\u003e`, "&", `\u0026`).Replace(readableCandidate)
			if string(validated) != expected {
				t.Fatalf("wrong validated bytes: %s", validated)
			}
			if err = e.Apply(); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(readFixture(t, e.Config), validated) || !bytes.Equal(readFixture(t, filepath.Join(d, "VALIDATED")), validated) {
				t.Fatal("deployed bytes differ from validation")
			}
			args := string(readFixture(t, filepath.Join(d, "ARGS")))
			selector := "-c"
			if directory {
				selector = "-C"
			}
			if !strings.Contains(args, "\n"+selector+"\n") || !strings.HasSuffix(args, "-D\n"+d+"\n") {
				t.Fatal("startup semantics lost", args)
			}
			assertMetadata(t, info, e.Config)
			h, err := e.History()
			if err != nil || len(h) != 1 {
				t.Fatal("backup missing", err)
			}
			if !bytes.Equal(readFixture(t, filepath.Join(e.StateDir, "history", h[0].ID+".json")), original) {
				t.Fatal("backup bytes changed")
			}
			if got := string(readFixture(t, filepath.Join(d, "SERVICE_LOG"))); strings.Count(got, "restart\n") != 1 {
				t.Fatal("expected one restart", got)
			}
			if _, err = os.Stat(filepath.Join(e.StateDir, "draft.json")); !os.IsNotExist(err) {
				t.Fatal("applied draft remains")
			}
		})
	}
}

func TestWhitespaceOnlyApplyIsNoOp(t *testing.T) {
	e, d := formattingEngine(t, true)
	original := readFixture(t, e.Config)
	info, err := os.Stat(e.Config)
	if err != nil {
		t.Fatal(err)
	}
	saveFixture(t, e, []byte(`{"log":{"level":"info"}}`))
	if err = e.Apply(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFixture(t, e.Config), original) {
		t.Fatal("format-only apply rewrote live file")
	}
	after, err := os.Stat(e.Config)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info, after) || !info.ModTime().Equal(after.ModTime()) {
		t.Fatal("format-only apply changed file metadata")
	}
	if _, err = os.Stat(filepath.Join(d, "SERVICE_LOG")); !os.IsNotExist(err) {
		t.Fatal("format-only apply touched service")
	}
	h, err := e.History()
	if err != nil || len(h) != 0 {
		t.Fatal("format-only apply created backup", err)
	}
	if _, err = os.Stat(filepath.Join(e.StateDir, "draft.json")); !os.IsNotExist(err) {
		t.Fatal("no-op draft remains")
	}
}

func TestFormattedApplyRollbackPreservesOriginal(t *testing.T) {
	e, d := formattingEngine(t, true)
	original := readFixture(t, e.Config)
	info, err := os.Stat(e.Config)
	if err != nil {
		t.Fatal(err)
	}
	saveFixture(t, e, []byte(compactCandidate))
	writeFixture(t, filepath.Join(d, "FAIL"), nil, 0600)
	if err = e.Apply(); err == nil {
		t.Fatal("failed restart accepted")
	}
	if !bytes.Equal(readFixture(t, e.Config), original) {
		t.Fatal("rollback changed original bytes")
	}
	assertMetadata(t, info, e.Config)
	if _, err = os.Stat(filepath.Join(e.StateDir, "draft.json")); err != nil {
		t.Fatal("rollback discarded draft")
	}
	if _, err = os.Stat(filepath.Join(e.StateDir, "transaction.json")); !os.IsNotExist(err) {
		t.Fatal("rollback transaction remains")
	}
}

func TestFormattingStillRejectsValidationFailureAndExternalChanges(t *testing.T) {
	for _, scenario := range []string{"invalid", "stale", "changed-during-validation", "noop-changed-during-validation"} {
		t.Run(scenario, func(t *testing.T) {
			e, d := formattingEngine(t, true)
			candidate := []byte(compactCandidate)
			if strings.HasPrefix(scenario, "noop") {
				candidate = []byte(`{"log":{"level":"info"}}`)
			}
			saveFixture(t, e, candidate)
			switch scenario {
			case "invalid":
				writeFixture(t, filepath.Join(d, "REJECT"), nil, 0600)
			case "stale":
				writeFixture(t, e.Config, []byte(`{"log":{"level":"error"}}`), 0640)
			default:
				t.Setenv("FORMAT_EXTERNAL_CHANGE", e.Config)
			}
			expected := readFixture(t, e.Config)
			if strings.Contains(scenario, "during") {
				expected = []byte(`{"log":{"level":"error"}}`)
			}
			if err := e.Apply(); err == nil {
				t.Fatal("unsafe apply accepted")
			}
			if !bytes.Equal(readFixture(t, e.Config), expected) {
				t.Fatal("live file overwritten")
			}
			if _, err := os.Stat(filepath.Join(d, "SERVICE_LOG")); !os.IsNotExist(err) {
				t.Fatal("unsafe apply touched service")
			}
			if _, err := os.Stat(filepath.Join(e.StateDir, "draft.json")); err != nil {
				t.Fatal("draft lost")
			}
		})
	}
}
