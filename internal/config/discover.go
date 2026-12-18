package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"
)

type User struct {
	Root string  `yaml:"root,omitempty"`
	Log  UserLog `yaml:"log,omitempty"`
}

type UserLog struct {
	Level  string `yaml:"level,omitempty"`
	Format string `yaml:"format,omitempty"`
}

func UserConfigPath() string {
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "hilo", "config.yaml")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "hilo", "config.yaml")
}

func LoadUser() (User, error) {
	var u User
	p := UserConfigPath()
	if p == "" {
		return u, nil
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return u, nil
	}
	if err != nil {
		return u, err
	}
	if err := yaml.Unmarshal(b, &u); err != nil {
		return u, fmt.Errorf("%s: %w", p, err)
	}
	return u, nil
}

var ErrNotFound = errors.New("no hilo.yaml found")

// Find locates the project configuration: flag, HILO_CONFIG, the nearest
// hilo.yaml from dir upward, then the user configuration's root.
func Find(flag, dir string, user User) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if env := os.Getenv("HILO_CONFIG"); env != "" {
		return env, nil
	}
	d, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		p := filepath.Join(d, FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	if user.Root != "" {
		root := user.Root
		if len(root) > 1 && root[:2] == "~/" {
			if home, err := os.UserHomeDir(); err == nil {
				root = filepath.Join(home, root[2:])
			}
		}
		p := filepath.Join(root, FileName)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
		return "", fmt.Errorf("%w: %s (from %s)", ErrNotFound, p, UserConfigPath())
	}
	return "", fmt.Errorf("%w in %s or its parents; pass --config, set HILO_CONFIG, or set root in %s", ErrNotFound, dir, UserConfigPath())
}
