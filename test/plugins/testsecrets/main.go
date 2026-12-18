// Command testsecrets is a secrets plugin for tests. Its TEST scheme
// stores plaintext behind a fixed prefix.
package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/ympons/hilo/pkg/pluginsdk"
)

const prefix = "hilo-test:"

type handler struct{}

func (handler) Decrypt(_ context.Context, _ string, ct []byte) ([]byte, error) {
	if os.Getenv("HILO_TEST_DENY") != "" {
		return nil, &pluginsdk.Error{Code: pluginsdk.CodeDenied, Message: "denied by HILO_TEST_DENY"}
	}
	pt, ok := bytes.CutPrefix(ct, []byte(prefix))
	if !ok {
		return nil, &pluginsdk.Error{Code: pluginsdk.CodeInvalid, Message: "not a TEST ciphertext"}
	}
	return pt, nil
}

func (handler) Encrypt(_ context.Context, _ string, pt []byte) ([]byte, error) {
	return append([]byte(prefix), pt...), nil
}

func main() {
	if log := os.Getenv("HILO_TEST_STDERR"); log != "" {
		fmt.Fprintln(os.Stderr, log)
	}
	schemes := strings.Fields(os.Getenv("HILO_TEST_SCHEMES"))
	if len(schemes) == 0 {
		schemes = []string{"TEST"}
	}
	if err := pluginsdk.ServeSecrets(context.Background(), schemes, handler{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
