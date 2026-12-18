package e2e

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestGettingStarted runs the console examples of docs/GETTING-STARTED.md
// that need no cluster and compares their output with the guide. Sections
// 3 to 5 run in examples/basic; section 7 runs in a project built from the
// guide's own YAML blocks.
func TestGettingStarted(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	doc, err := os.ReadFile(filepath.Join(root, "docs", "GETTING-STARTED.md"))
	if err != nil {
		t.Fatal(err)
	}
	sections := splitSections(string(doc))
	example := filepath.Join(root, "examples", "basic")
	ran := 0
	for _, s := range sections {
		var dir string
		switch {
		case strings.HasPrefix(s.heading, "## 3."), strings.HasPrefix(s.heading, "## 4."), strings.HasPrefix(s.heading, "## 5."):
			dir = example
		case strings.HasPrefix(s.heading, "## 7."):
			dir = t.TempDir()
			writeProject(t, dir, s.blocks)
		default:
			continue
		}
		for _, b := range s.blocks {
			if b.lang != "console" {
				continue
			}
			for _, c := range splitCommands(b.lines) {
				ran++
				t.Run(c.cmd, func(t *testing.T) {
					got := runDocCommand(t, dir, c.cmd)
					if msg := matchLines(c.want, got); msg != "" {
						t.Errorf("%s\n--- output ---\n%s", msg, strings.Join(got, "\n"))
					}
				})
			}
		}
	}
	if ran < 6 {
		t.Fatalf("ran %d examples from the guide; its sections or code blocks moved", ran)
	}
}

type section struct {
	heading string
	blocks  []block
}

type block struct {
	lang  string
	lines []string
}

func splitSections(doc string) []section {
	var out []section
	var cur *section
	var blk *block
	for _, line := range strings.Split(doc, "\n") {
		switch {
		case blk != nil && strings.TrimSpace(line) == "```":
			cur.blocks = append(cur.blocks, *blk)
			blk = nil
		case blk != nil:
			blk.lines = append(blk.lines, line)
		case strings.HasPrefix(line, "## "):
			out = append(out, section{heading: line})
			cur = &out[len(out)-1]
		case cur != nil && strings.HasPrefix(strings.TrimSpace(line), "```"):
			blk = &block{lang: strings.TrimPrefix(strings.TrimSpace(line), "```")}
		}
	}
	return out
}

var rxPathComment = regexp.MustCompile(`^# ([\w./-]+\.yaml)$`)

func writeProject(t *testing.T, dir string, blocks []block) {
	t.Helper()
	n := 0
	for _, b := range blocks {
		if b.lang != "yaml" || len(b.lines) == 0 {
			continue
		}
		m := rxPathComment.FindStringSubmatch(b.lines[0])
		if m == nil {
			continue
		}
		p := filepath.Join(dir, filepath.FromSlash(m[1]))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(strings.Join(b.lines[1:], "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n == 0 {
		t.Fatal("found no project files in the guide")
	}
}

type docCommand struct {
	cmd  string
	want []string
}

func splitCommands(lines []string) []docCommand {
	var out []docCommand
	for _, l := range lines {
		if c, ok := strings.CutPrefix(l, "$ "); ok {
			out = append(out, docCommand{cmd: c})
			continue
		}
		if len(out) > 0 {
			out[len(out)-1].want = append(out[len(out)-1].want, l)
		}
	}
	return out
}

func runDocCommand(t *testing.T, dir, line string) []string {
	t.Helper()
	args := strings.Fields(line)
	if args[0] != "hilo" {
		t.Fatalf("not a hilo command: %s", line)
	}
	cmd := exec.Command(filepath.Join(h.Bin, "hilo"), args[1:]...)
	cmd.Dir = dir
	home := t.TempDir()
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"NO_COLOR=1",
		"HILO_LOG_FORMAT=text",
		"AWS_EC2_METADATA_DISABLED=true",
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v\n%s", line, err, out.String())
	}
	return strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
}

// matchLines compares output with the guide. A line holding only "…"
// stands for any number of lines.
func matchLines(want, got []string) string {
	i, gap := 0, false
	for _, w := range want {
		w = strings.TrimRight(w, " ")
		if w == "…" {
			gap = true
			continue
		}
		if gap {
			for i < len(got) && strings.TrimRight(got[i], " ") != w {
				i++
			}
			gap = false
		}
		if i >= len(got) || strings.TrimRight(got[i], " ") != w {
			return "the guide shows " + quote(w) + " but the output does not have it there"
		}
		i++
	}
	if !gap && i < len(got) {
		return "the output has more lines than the guide shows, starting with " + quote(got[i])
	}
	return ""
}

func quote(s string) string { return "\"" + s + "\"" }
