package secrets

import (
	"bytes"
	"strings"
	"testing"
)

func FuzzTokenParse(f *testing.F) {
	f.Add("a: ENC[KMS,YWJj]\n", []byte("abc"), "KMS", 7, 4)
	f.Add("ENC[PKCS7,YW\n    Jj]", []byte{0, 1, 2, 255}, "PKCS7", 1, 0)
	f.Add("ENC[", []byte(""), "T_1", 0, 2)
	f.Add("x ENC[] ENC[A,] ENC[A,=]", []byte("\n"), "A", 3, 9)
	f.Fuzz(func(t *testing.T, s string, ct []byte, scheme string, width, indent int) {
		for _, tk := range FindTokens(s) {
			if tk.Start < 0 || tk.End > len(s) || tk.Start >= tk.End || tk.Line < 1 {
				t.Fatalf("bad token %+v in %q", tk, s)
			}
			if !strings.HasPrefix(s[tk.Start:], "ENC[") || s[tk.End-1] != ']' {
				t.Fatalf("token bounds %q", s[tk.Start:tk.End])
			}
			if want := 1 + strings.Count(s[:tk.Start], "\n"); tk.Line != want {
				t.Fatalf("line %d want %d", tk.Line, want)
			}
			_, _ = tk.Ciphertext()
		}
		_ = HasToken(s)

		if !rxSchemeName.MatchString(scheme) || len(ct) == 0 {
			return
		}
		tok := Format(scheme, ct)
		indent = indent % 16
		if indent < 0 {
			indent = -indent
		}
		width = width % 128
		for _, text := range []string{tok, "k: " + tok + " tail", Wrap(tok, width, indent)} {
			got := FindTokens(text)
			if len(got) != 1 {
				t.Fatalf("%q: %d tokens", text, len(got))
			}
			if got[0].Scheme != scheme {
				t.Fatalf("scheme %q want %q", got[0].Scheme, scheme)
			}
			pt, err := got[0].Ciphertext()
			if err != nil {
				t.Fatalf("%q: %v", text, err)
			}
			if !bytes.Equal(pt, ct) {
				t.Fatalf("round trip %x want %x", pt, ct)
			}
		}
	})
}
