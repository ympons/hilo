// Command testcmd is a command plugin for tests. It prints its arguments
// and the environment it received, then exits with $TESTCMD_EXIT.
package main

import (
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
)

func main() {
	fmt.Println("args:", strings.Join(os.Args[1:], " "))
	env := os.Environ()
	sort.Strings(env)
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case strings.HasPrefix(k, "HILO_"), k == "SECRET_TOKEN", k == "ALLOWED_VAR":
			fmt.Println("env:", kv)
		}
	}
	code, _ := strconv.Atoi(os.Getenv("TESTCMD_EXIT"))
	os.Exit(code)
}
