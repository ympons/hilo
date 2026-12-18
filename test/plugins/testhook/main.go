// Command testhook is a hook plugin for tests. post-render appends a
// ConfigMap hook-marker-CHART naming the target; deploy events are appended
// to $HOOK_LOG.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/ympons/hilo/pkg/pluginsdk"
)

var source = regexp.MustCompile(`(?m)^# Source: ([^/\s]+)/`)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: testhook EVENT")
		os.Exit(2)
	}
	if os.Getenv("HOOK_FAIL") == os.Args[1] {
		fmt.Fprintln(os.Stderr, "failing", os.Args[1], "as asked")
		os.Exit(1)
	}
	env, err := pluginsdk.ReadEnv()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	switch os.Args[1] {
	case pluginsdk.EventPostRender:
		in, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(1)
		}
		name := "none"
		if n, ok := env.Target["name"].(string); ok {
			name = n
		}
		marker := "hook-marker"
		if m := source.FindSubmatch(in); m != nil {
			marker += "-" + string(m[1])
		}
		os.Stdout.Write(in)
		fmt.Printf("---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: %s\ndata:\n  target: %q\n", marker, name)
	default:
		ev, err := pluginsdk.ReadEvent(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		f, err := os.OpenFile(os.Getenv("HOOK_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		defer f.Close()
		json.NewEncoder(f).Encode(ev)
		fmt.Println("recorded", ev.Event, ev.Release.Name)
	}
}
