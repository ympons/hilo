// Package envfile extracts ConfigMaps from rendered manifests and writes
// their data as environment files.
package envfile

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v3"
)

// Formats.
const (
	Dotenv = "dotenv"
	Export = "export"
	JSON   = "json"
)

// KV is one variable.
type KV struct {
	Key   string
	Value string
}

// ConfigMap is a ConfigMap found in rendered manifests.
type ConfigMap struct {
	Name      string
	Namespace string
	Data      []KV
	Manifest  string
}

// ConfigMaps returns the ConfigMaps in manifests in document order, with
// data keys in document order.
func ConfigMaps(manifests string) ([]ConfigMap, error) {
	dec := yaml.NewDecoder(strings.NewReader(manifests))
	var out []ConfigMap
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
			continue
		}
		root := doc.Content[0]
		if scalar(field(root, "kind")) != "ConfigMap" {
			continue
		}
		meta := field(root, "metadata")
		cm := ConfigMap{Name: scalar(field(meta, "name")), Namespace: scalar(field(meta, "namespace"))}
		if data := field(root, "data"); data != nil && data.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(data.Content); i += 2 {
				v := data.Content[i+1]
				if v.Kind != yaml.ScalarNode {
					return nil, fmt.Errorf("ConfigMap %s: data.%s is not a string", cm.Name, data.Content[i].Value)
				}
				val := v.Value
				if v.Tag == "!!null" {
					val = ""
				}
				cm.Data = append(cm.Data, KV{Key: data.Content[i].Value, Value: val})
			}
		}
		b, err := yaml.Marshal(&doc)
		if err != nil {
			return nil, err
		}
		cm.Manifest = string(b)
		out = append(out, cm)
	}
}

func field(m *yaml.Node, key string) *yaml.Node {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func scalar(n *yaml.Node) string {
	if n == nil || n.Kind != yaml.ScalarNode {
		return ""
	}
	return n.Value
}

// Pick selects the ConfigMap named name, or the only one when name is
// empty.
func Pick(cms []ConfigMap, name string) (ConfigMap, error) {
	if name != "" {
		for _, c := range cms {
			if c.Name == name {
				return c, nil
			}
		}
		return ConfigMap{}, fmt.Errorf("no ConfigMap named %q is rendered", name)
	}
	switch len(cms) {
	case 0:
		return ConfigMap{}, errors.New("the app renders no ConfigMap")
	case 1:
		return cms[0], nil
	}
	names := make([]string, len(cms))
	for i, c := range cms {
		names[i] = c.Name
	}
	return ConfigMap{}, fmt.Errorf("the app renders several ConfigMaps (%s); pick one with --configmap or env.configmap", strings.Join(names, ", "))
}

var (
	rxSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]*$`)
	rxKey  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Write writes vars in format.
func Write(w io.Writer, format string, vars []KV) error {
	if format != JSON {
		for _, kv := range vars {
			if !rxKey.MatchString(kv.Key) {
				return fmt.Errorf("%q is not a valid variable name", kv.Key)
			}
		}
	}
	bw := bufio.NewWriter(w)
	switch format {
	case Dotenv:
		for _, kv := range vars {
			fmt.Fprintf(bw, "%s=%s\n", kv.Key, dotenvQuote(kv.Value))
		}
	case Export:
		for _, kv := range vars {
			fmt.Fprintf(bw, "export %s=%s\n", kv.Key, ShellQuote(kv.Value))
		}
	case JSON:
		var b bytes.Buffer
		b.WriteString("{")
		for i, kv := range vars {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("\n  ")
			k, _ := json.Marshal(kv.Key)
			v, _ := json.Marshal(kv.Value)
			b.Write(k)
			b.WriteString(": ")
			b.Write(v)
		}
		if len(vars) > 0 {
			b.WriteString("\n")
		}
		b.WriteString("}\n")
		if _, err := bw.Write(b.Bytes()); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown env format %q (want dotenv, export or json)", format)
	}
	return bw.Flush()
}

// ShellQuote quotes s for a POSIX shell, leaving it bare when that is safe.
func ShellQuote(s string) string {
	if rxSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func dotenvQuote(s string) string {
	if rxSafe.MatchString(s) {
		return s
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, `$`, `\$`, "`", "\\`")
	return `"` + r.Replace(s) + `"`
}

// Parse reads `KEY=value` and `export KEY=value` lines. Values may be
// bare, single-quoted as ShellQuote writes them, or double-quoted as the
// dotenv format writes them; a quoted value may span lines. Blank lines and
// # comments are skipped.
func Parse(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	sc.Split(splitLF)
	n := 0
	for sc.Scan() {
		n++
		start := n
		line := strings.TrimLeftFunc(sc.Text(), unicode.IsSpace)
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || !rxKey.MatchString(k) {
			return nil, fmt.Errorf("line %d: expected KEY=value", n)
		}
		var q quoteState
		if v != "" && (v[0] == '\'' || v[0] == '"') {
			q.feed(v)
		}
		var b strings.Builder
		b.WriteString(v)
		for q.open != 0 && sc.Scan() {
			n++
			b.WriteByte('\n')
			q.feed("\n")
			b.WriteString(sc.Text())
			q.feed(sc.Text())
		}
		v = b.String()
		val, err := unquote(strings.TrimRightFunc(v, unicode.IsSpace))
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", start, err)
		}
		out[k] = val
	}
	return out, sc.Err()
}

func splitLF(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

type quoteState struct {
	open byte
	esc  bool
}

func (q *quoteState) feed(s string) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case q.esc:
			q.esc = false
		case q.open != '\'' && c == '\\':
			q.esc = true
		case q.open == 0 && (c == '\'' || c == '"'):
			q.open = c
		case c == q.open:
			q.open = 0
		}
	}
}

func unquote(v string) (string, error) {
	switch {
	case v == "":
		return "", nil
	case v[0] == '\'':
		var b strings.Builder
		for len(v) > 0 {
			if v[0] == '\'' {
				end := strings.IndexByte(v[1:], '\'')
				if end < 0 {
					return "", errors.New("unterminated single quote")
				}
				b.WriteString(v[1 : end+1])
				v = v[end+2:]
				continue
			}
			if strings.HasPrefix(v, `\'`) {
				b.WriteByte('\'')
				v = v[2:]
				continue
			}
			return "", errors.New("unexpected text after quoted value")
		}
		return b.String(), nil
	case v[0] == '"':
		if len(v) < 2 || v[len(v)-1] != '"' {
			return "", errors.New("unterminated double quote")
		}
		var b strings.Builder
		in := v[1 : len(v)-1]
		for i := 0; i < len(in); i++ {
			c := in[i]
			if c != '\\' || i+1 == len(in) {
				b.WriteByte(c)
				continue
			}
			i++
			switch in[i] {
			case 'n':
				b.WriteByte('\n')
			case 'r':
				b.WriteByte('\r')
			default:
				b.WriteByte(in[i])
			}
		}
		return b.String(), nil
	}
	return v, nil
}
