package version

import (
	"encoding/json"
	"runtime"
	"strings"
	"testing"
)

func TestGet(t *testing.T) {
	i := Get()
	if i.Go != runtime.Version() || i.Platform != runtime.GOOS+"/"+runtime.GOARCH || i.PluginProtocol != 1 {
		t.Fatalf("%+v", i)
	}
	if i.Version == "" {
		t.Fatal("version must not be empty")
	}
}

func TestLinkerValuesWin(t *testing.T) {
	old := [3]string{Version, Commit, Date}
	t.Cleanup(func() { Version, Commit, Date = old[0], old[1], old[2] })
	Version, Commit, Date = "v1.2.3", "abc123", "2024-01-01T00:00:00Z"
	i := Get()
	if i.Version != "v1.2.3" || i.Commit != "abc123" || i.Date != "2024-01-01T00:00:00Z" {
		t.Fatalf("%+v", i)
	}
	b, err := json.Marshal(i)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"version":"v1.2.3"`, `"commit":"abc123"`, `"pluginProtocol":1`, `"helmSDK":`, `"platform":`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("missing %s in %s", k, b)
		}
	}
}
