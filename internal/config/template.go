package config

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var rxTemplate = regexp.MustCompile(`%\{([^}]*)\}`)

// Context is what a config template can reference.
type Context struct {
	Vars    map[string]string
	Lenient bool
	Now     time.Time
	Match   []string
	Getenv  func(string) (string, bool)
}

// Expand evaluates %{name}, %{env:NAME}, %{time:LAYOUT}, %{match:N},
// %{os} and %{arch} in tpl.
func Expand(tpl string, c Context) (string, error) {
	var firstErr error
	out := rxTemplate.ReplaceAllStringFunc(tpl, func(m string) string {
		expr := m[2 : len(m)-1]
		v, err := c.eval(expr)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s in %q: %w", m, tpl, err)
		}
		return v
	})
	return out, firstErr
}

func (c Context) eval(expr string) (string, error) {
	kind, arg, hasArg := strings.Cut(expr, ":")
	if hasArg {
		switch kind {
		case "env":
			get := c.Getenv
			if get == nil {
				get = os.LookupEnv
			}
			v, ok := get(arg)
			if !ok {
				return "", fmt.Errorf("environment variable %s is not set", arg)
			}
			return v, nil
		case "time":
			now := c.Now
			if now.IsZero() {
				now = time.Now()
			}
			return now.UTC().Format(arg), nil
		case "match":
			n, err := strconv.Atoi(arg)
			if err != nil || n < 0 || n >= len(c.Match) {
				return "", fmt.Errorf("no capture group %s", arg)
			}
			return c.Match[n], nil
		}
	}
	switch expr {
	case "os":
		return runtime.GOOS, nil
	case "arch":
		return runtime.GOARCH, nil
	}
	if v, ok := c.Vars[expr]; ok {
		return v, nil
	}
	if c.Lenient {
		return "", nil
	}
	return "", fmt.Errorf("unknown name %q", expr)
}
