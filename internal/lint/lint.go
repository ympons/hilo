// Package lint checks configuration data files.
package lint

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ympons/hilo/internal/secrets"
	"github.com/ympons/hilo/internal/yamlx"
)

// Rule names.
const (
	RuleYAML         = "yaml"
	RuleYAML11       = "yaml11"
	RuleFQDN         = "fqdn"
	RuleSecrets      = "secrets"
	RulePlaceholders = "placeholders"
)

// Finding is one problem at a file and line.
type Finding struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

func (f Finding) String() string {
	return fmt.Sprintf("%s:%d: %s: %s", f.File, f.Line, f.Rule, f.Message)
}

// Sort orders findings by file, line and rule.
func Sort(fs []Finding) {
	sort.SliceStable(fs, func(i, j int) bool {
		a, b := fs[i], fs[j]
		if a.File != b.File {
			return a.File < b.File
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		return a.Rule < b.Rule
	})
}

var (
	rxWhere  = regexp.MustCompile(`^line (\d+): `)
	rxAnchor = regexp.MustCompile(`^unknown anchor '(.*)' referenced$`)
)

// parserProblems are the YAML parser errors whose reported line counts
// from zero; scanner errors count from one.
var parserProblems = map[string]bool{
	"did not find expected '-' indicator":    true,
	"did not find expected ',' or ']'":       true,
	"did not find expected ',' or '}'":       true,
	"did not find expected <document start>": true,
	"did not find expected <stream-start>":   true,
	"did not find expected key":              true,
	"did not find expected node content":     true,
	"found duplicate %TAG directive":         true,
	"found duplicate %YAML directive":        true,
	"found incompatible YAML document":       true,
	"found undefined tag handle":             true,
}

func syntaxLine(msg string, data []byte) (int, string) {
	if m := rxWhere.FindStringSubmatch(msg); m != nil {
		line, _ := strconv.Atoi(m[1])
		msg = msg[len(m[0]):]
		if parserProblems[msg] {
			line++
		}
		return line, msg
	}
	if m := rxAnchor.FindStringSubmatch(msg); m != nil {
		for i, l := range strings.Split(string(data), "\n") {
			if strings.Contains(l, "*"+m[1]) {
				return i + 1, msg
			}
		}
	}
	return 1, msg
}

// YAML checks that the file parses as YAML 1.2 with a mapping (or nothing)
// at the top and no duplicate keys.
func YAML(file string, data []byte) []Finding {
	v, err := yamlx.DecodeOrdered(data, "")
	if err != nil {
		line := 0
		var ye *yamlx.Error
		msg := err.Error()
		if errors.As(err, &ye) {
			line, msg = ye.Line, ye.Msg
		}
		msg = strings.TrimPrefix(msg, "yaml: ")
		if line == 0 {
			line, msg = syntaxLine(msg, data)
		}
		return []Finding{{File: file, Line: line, Rule: RuleYAML, Message: msg}}
	}
	if _, err := yamlx.AsMap(v, ""); err != nil {
		var ye *yamlx.Error
		msg := err.Error()
		if errors.As(err, &ye) {
			msg = ye.Msg
		}
		return []Finding{{File: file, Line: 1, Rule: RuleYAML, Message: msg}}
	}
	return nil
}

var (
	rxBool11  = regexp.MustCompile(`^(?i:y|n|yes|no|on|off)$`)
	rxOctal11 = regexp.MustCompile(`^[-+]?0[0-9_]+$`)
	rxSexa11  = regexp.MustCompile(`^[-+]?[0-9][0-9_]*(?::[0-5]?[0-9])+(?:\.[0-9_]*)?$`)
	rxUnder11 = regexp.MustCompile(`^[-+]?(?:0b[01_]+|0x[0-9a-fA-F_]+|[0-9][0-9_]*(?:\.[0-9_]*)?(?:[eE][-+]?[0-9]+)?)$`)
	rxComma11 = regexp.MustCompile(`^[-+]?[0-9][0-9_,]*(?:\.[0-9_]*)?$`)
	rxText11  = regexp.MustCompile(`^[-+]?(?:0[0-9_]*[89][0-9_]*|0o[0-7]+)$`)
	rxExp12   = regexp.MustCompile(`^[-+]?(?:\.[0-9]+|[0-9]+(?:\.[0-9]*)?)[eE][-+]?[0-9]+$`)
	rxExp11   = regexp.MustCompile(`^[-+]?[0-9]*\.[0-9]*[eE][-+][0-9]+$`)
)

// YAML11 reports plain scalars that YAML 1.1 reads differently from
// YAML 1.2.
func YAML11(file string, data []byte) []Finding {
	docs, err := yamlx.Documents(data)
	if err != nil {
		return nil
	}
	var out []Finding
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n.Kind == yaml.ScalarNode && n.Style == 0 {
			if msg := yaml11(n.Value); msg != "" {
				out = append(out, Finding{File: file, Line: n.Line, Rule: RuleYAML11, Message: msg})
			}
		}
		for _, c := range n.Content {
			walk(c)
		}
	}
	for _, d := range docs {
		walk(d)
	}
	return out
}

func yaml11(v string) string {
	switch {
	case rxBool11.MatchString(v) && !strings.EqualFold(v, "true") && !strings.EqualFold(v, "false"):
		return fmt.Sprintf("YAML 1.1 reads %s as a boolean; quote it", v)
	case rxText11.MatchString(v), rxExp12.MatchString(v) && !rxExp11.MatchString(v):
		return fmt.Sprintf("YAML 1.1 reads %s as text but YAML 1.2 as a number; quote it", v)
	case strings.Contains(v, ",") && rxComma11.MatchString(v):
		return fmt.Sprintf("Ruby's YAML 1.1 parser reads %s as a number, ignoring the commas; quote it", v)
	case rxOctal11.MatchString(v):
		return fmt.Sprintf("YAML 1.1 reads %s as an octal number; quote it or remove the leading 0", v)
	case rxSexa11.MatchString(v):
		return fmt.Sprintf("YAML 1.1 reads %s as a base-60 number; quote it", v)
	case strings.Contains(v, "_") && rxUnder11.MatchString(v):
		return fmt.Sprintf("YAML 1.1 reads %s as a number without the underscores; quote it or remove them", v)
	}
	return ""
}

var rxSvc = regexp.MustCompile(`[A-Za-z0-9-]+\.svc`)

// FQDN reports in-cluster service names that stop at .svc instead of
// continuing with .<domain>.
func FQDN(file string, data []byte, domain string) []Finding {
	var out []Finding
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	n := 0
	suffix := "." + domain
	for sc.Scan() {
		n++
		line := sc.Text()
		rest := line
		for {
			loc := rxSvc.FindStringIndex(rest)
			if loc == nil {
				break
			}
			after := rest[loc[1]:]
			if !strings.HasPrefix(after, suffix) && !startsWord(after) {
				start := loc[0]
				for start > 0 && (startsWord(rest[start-1:]) || rest[start-1] == '.') {
					start--
				}
				host := rest[start:loc[1]]
				out = append(out, Finding{File: file, Line: n, Rule: RuleFQDN,
					Message: fmt.Sprintf("%s: use the fully qualified name %s%s", host, host, suffix)})
				break
			}
			rest = after
		}
	}
	return out
}

func startsWord(s string) bool {
	if s == "" {
		return false
	}
	c := s[0]
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-'
}

// Secrets checks the tokens in files. Without offline every token must
// also decrypt.
func Secrets(ctx context.Context, reg *secrets.Registry, files []string, offline bool) ([]Finding, error) {
	fs, _, err := reg.Verify(ctx, files, offline)
	if err != nil {
		return nil, err
	}
	out := make([]Finding, len(fs))
	for i, f := range fs {
		out[i] = Finding{File: f.File, Line: f.Line, Rule: RuleSecrets, Message: f.Message}
	}
	return out, nil
}

// Files runs the per-file rules over files.
func Files(files []string, rules map[string]bool, domain string) ([]Finding, error) {
	var out []Finding
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if rules[RuleYAML] {
			out = append(out, YAML(f, data)...)
		}
		if rules[RuleYAML11] {
			out = append(out, YAML11(f, data)...)
		}
		if rules[RuleFQDN] {
			out = append(out, FQDN(f, data, domain)...)
		}
	}
	return out, nil
}
