package cli

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/spf13/cobra"

	"github.com/ympons/hilo/internal/output"
	"github.com/ympons/hilo/internal/project"
	"github.com/ympons/hilo/internal/secrets"
)

func (a *App) secretsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "secrets", Short: "Encrypt, decrypt, rotate and verify ENC tokens"}
	pf := cmd.PersistentFlags()
	pf.StringVar(&a.kmsKey, "key", "", "KMS key for encryption (default: secrets.kms.key)")
	pf.StringVar(&a.kmsRole, "role", "", "IAM role to assume for the KMS scheme")
	pf.StringVarP(&a.secretsTarget, "target", "t", "", "use the KMS region and role of this target")
	cmd.AddCommand(a.secretsEncrypt(), a.secretsDecrypt(), a.secretsRotate(), a.secretsVerify())
	return cmd
}

func (a *App) registry() (*project.Project, *secrets.Registry, error) {
	p, err := a.Project()
	if err != nil {
		return nil, nil, err
	}
	t, _, err := a.lookupTarget(p, a.secretsTarget)
	if err != nil || t == nil {
		return p, p.Secrets, err
	}
	r, err := p.SecretsFor(t.Vars())
	return p, r, err
}

func (a *App) secretsEncrypt() *cobra.Command {
	var scheme string
	var wrap, indent int
	cmd := &cobra.Command{
		Use:   "encrypt",
		Short: "Encrypt stdin and print an ENC token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if wrap < 0 || indent < 0 {
				return output.UsageError("--wrap and --indent must not be negative")
			}
			pt, err := io.ReadAll(a.Stdin)
			if err != nil {
				return err
			}
			if len(pt) == 0 {
				return output.UsageError("nothing to encrypt: pass the plaintext on stdin")
			}
			_, reg, err := a.registry()
			if err != nil {
				return err
			}
			tok, err := reg.Encrypt(cmd.Context(), scheme, pt)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(a.Stdout, secrets.Wrap(tok, wrap, indent))
			return err
		},
	}
	f := cmd.Flags()
	f.StringVar(&scheme, "scheme", "", "scheme to encrypt with (default: secrets.default)")
	f.IntVar(&wrap, "wrap", 0, "split the token into lines of this many characters")
	f.IntVar(&indent, "indent", 4, "spaces before each continuation line when wrapping")
	return cmd
}

var rxPasted = regexp.MustCompile(`^>?(ENC\[.*\])$`)

func (a *App) secretsDecrypt() *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "decrypt",
		Short: "Decrypt a token from stdin, or every token in a file",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, reg, err := a.registry()
			if err != nil {
				return err
			}
			if file != "" {
				return a.decryptFile(cmd, reg, file)
			}
			raw, err := io.ReadAll(a.Stdin)
			if err != nil {
				return err
			}
			in := strings.Join(strings.Fields(string(raw)), "")
			m := rxPasted.FindStringSubmatch(in)
			if m == nil {
				return output.UsageError("stdin holds no ENC token")
			}
			toks := secrets.FindTokens(m[1])
			if len(toks) != 1 || toks[0].Start != 0 || toks[0].End != len(m[1]) {
				return output.UsageError("stdin must hold exactly one ENC token")
			}
			pt, err := reg.DecryptToken(cmd.Context(), toks[0])
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(a.Stdout, strings.TrimRight(pt, "\n"))
			return err
		},
	}
	cmd.Flags().StringVar(&file, "file", "", "print FILE with every token replaced by its plaintext")
	return cmd
}

func (a *App) decryptFile(cmd *cobra.Command, reg *secrets.Registry, file string) error {
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	src := string(b)
	var out strings.Builder
	last := 0
	for _, t := range secrets.FindTokens(src) {
		pt, err := reg.DecryptToken(cmd.Context(), t)
		if err != nil {
			return fmt.Errorf("%s:%d: %w", file, t.Line, err)
		}
		out.WriteString(src[last:t.Start])
		out.WriteString(secrets.Chomp(pt))
		last = t.End
	}
	out.WriteString(src[last:])
	_, err = io.WriteString(a.Stdout, out.String())
	return err
}

func (a *App) dataPaths(p *project.Project, args []string) ([]string, error) {
	if len(args) == 0 {
		args = []string{p.Config.Path(p.Config.Paths.Data)}
	}
	return secrets.DataFiles(args)
}

func (a *App) secretsRotate() *cobra.Command {
	var scheme string
	var dryRun bool
	cmd := &cobra.Command{
		Use:   "rotate [PATH...]",
		Short: "Re-encrypt every token in the data files with the current key",
		RunE: func(cmd *cobra.Command, args []string) error {
			p, reg, err := a.registry()
			if err != nil {
				return err
			}
			files, err := a.dataPaths(p, args)
			if err != nil {
				return err
			}
			n, err := reg.Rotate(cmd.Context(), files, scheme, dryRun)
			if err != nil {
				return err
			}
			verb := "rotated"
			if dryRun {
				verb = "would rotate"
			}
			a.Logger.Info(verb, "tokens", n, "files", len(files))
			return nil
		},
	}
	cmd.Flags().StringVar(&scheme, "scheme", "", "scheme for the new tokens (default: secrets.default)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "decrypt and encrypt every token without writing files")
	return cmd
}

func (a *App) secretsVerify() *cobra.Command {
	var format string
	var offline bool
	cmd := &cobra.Command{
		Use:   "verify [PATH...]",
		Short: "Check that every token in the data files decrypts",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := checkFormat(format); err != nil {
				return err
			}
			p, reg, err := a.registry()
			if err != nil {
				return err
			}
			files, err := a.dataPaths(p, args)
			if err != nil {
				return err
			}
			findings, n, err := reg.Verify(cmd.Context(), files, offline)
			if err != nil {
				return err
			}
			if findings == nil {
				findings = []secrets.Finding{}
			}
			for i := range findings {
				findings[i].File = a.display(findings[i].File)
			}
			if err := output.Write(a.Stdout, format, findings, func(w io.Writer) error {
				for _, f := range findings {
					fmt.Fprintf(w, "%s:%d: %s\n", f.File, f.Line, a.Redactor.Redact(f.Message))
				}
				return nil
			}); err != nil {
				return err
			}
			a.Logger.Info("verified", "tokens", n, "files", len(files), "failures", len(findings))
			if len(findings) > 0 {
				return output.Silent(output.ExitFailure)
			}
			return nil
		},
	}
	addFormatFlag(cmd, &format)
	cmd.Flags().BoolVar(&offline, "offline", false, "check token syntax and schemes without decrypting")
	return cmd
}
