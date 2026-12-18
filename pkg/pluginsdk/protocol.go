// Package pluginsdk holds the hilo plugin protocol types and helpers for
// plugins written in Go.
package pluginsdk

import "encoding/json"

// Protocol is the plugin protocol version this package implements.
const Protocol = 1

// Plugin kinds.
const (
	KindCommand = "command"
	KindSecrets = "secrets"
	KindHook    = "hook"
)

// Hook events.
const (
	EventPostRender = "post-render"
	EventPreDeploy  = "pre-deploy"
	EventPostDeploy = "post-deploy"
)

// Secrets operations.
const (
	OpDecrypt = "decrypt"
	OpEncrypt = "encrypt"
)

// Error codes a secrets plugin may return.
const (
	CodeDenied      = "denied"
	CodeInvalid     = "invalid"
	CodeUnavailable = "unavailable"
	CodeInternal    = "internal"
)

// Environment variables hilo sets for plugins.
const (
	EnvBin      = "HILO_BIN"
	EnvConfig   = "HILO_CONFIG"
	EnvRoot     = "HILO_ROOT"
	EnvProtocol = "HILO_PROTOCOL"
	EnvLogLevel = "HILO_LOG_LEVEL"
	EnvTarget   = "HILO_TARGET"
)

// Hello is the first line each side sends in a secrets session.
type Hello struct {
	Type     string   `json:"type"`
	Protocol int      `json:"protocol"`
	Hilo     string   `json:"hilo,omitempty"`
	Schemes  []string `json:"schemes,omitempty"`
	Ops      []string `json:"ops,omitempty"`
}

// Request asks a secrets plugin to decrypt or encrypt. Ciphertext is
// base64; plaintext is UTF-8 text.
type Request struct {
	ID         string `json:"id"`
	Op         string `json:"op"`
	Scheme     string `json:"scheme"`
	Ciphertext string `json:"ciphertext,omitempty"`
	Plaintext  string `json:"plaintext,omitempty"`
}

// Response answers the request with the same ID.
type Response struct {
	ID         string  `json:"id"`
	Plaintext  *string `json:"plaintext,omitempty"`
	Ciphertext *string `json:"ciphertext,omitempty"`
	Error      *Error  `json:"error,omitempty"`
}

// Error is a failed request.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

// Event is sent on stdin to pre-deploy and post-deploy hooks.
type Event struct {
	Protocol int               `json:"protocol"`
	Event    string            `json:"event"`
	DryRun   bool              `json:"dryRun"`
	Release  Release           `json:"release"`
	Target   map[string]string `json:"target,omitempty"`
	Status   string            `json:"status,omitempty"`
	Error    string            `json:"error,omitempty"`
}

// Release describes the release an event is about.
type Release struct {
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	Chart      string `json:"chart"`
	Version    string `json:"version"`
	AppVersion string `json:"appVersion"`
}

// Manifest is the content of a plugin's hilo-plugin.yaml.
type Manifest struct {
	APIVersion  string   `yaml:"apiVersion" json:"apiVersion"`
	Name        string   `yaml:"name" json:"name"`
	Version     string   `yaml:"version" json:"version"`
	Kind        string   `yaml:"kind" json:"kind"`
	Protocol    int      `yaml:"protocol" json:"protocol"`
	Description string   `yaml:"description,omitempty" json:"description,omitempty"`
	Exec        string   `yaml:"exec" json:"exec"`
	Env         []string `yaml:"env,omitempty" json:"env,omitempty"`
	Schemes     []string `yaml:"schemes,omitempty" json:"schemes,omitempty"`
	Events      []string `yaml:"events,omitempty" json:"events,omitempty"`
}

// ManifestFile is the manifest's file name at the plugin root.
const ManifestFile = "hilo-plugin.yaml"

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
