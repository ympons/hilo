package output

import (
	"bytes"
	"testing"
	"time"
)

func TestWriteYAMLUsesJSONKeys(t *testing.T) {
	type row struct {
		AppVersion string         `json:"appVersion"`
		Took       time.Duration  `json:"took"`
		Note       string         `json:"note,omitempty"`
		Version    string         `json:"version"`
		Nested     map[string]any `json:"nested"`
	}
	var b bytes.Buffer
	if err := Write(&b, FormatYAML, []row{{AppVersion: "1.0", Took: time.Second, Version: "010", Nested: map[string]any{"b": 1, "a": "yes"}}}, nil); err != nil {
		t.Fatal(err)
	}
	want := "- appVersion: \"1.0\"\n  took: 1000000000\n  version: \"010\"\n  nested:\n    a: \"yes\"\n    b: 1\n"
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
	b.Reset()
	if err := Write(&b, FormatYAML, map[string]any{"x": 1.5, "y": []any{"a", true}}, nil); err != nil {
		t.Fatal(err)
	}
	if b.String() != "x: 1.5\n\"y\":\n  - a\n  - true\n" {
		t.Fatalf("native = %q", b.String())
	}
}
