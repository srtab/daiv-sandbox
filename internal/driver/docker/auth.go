package docker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/docker/api/types/registry"
)

type authEntry struct {
	Auth          string `json:"auth"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identitytoken"`
}

type dockerConfig struct {
	auths      map[string]registry.AuthConfig
	hasHelpers bool
}

var hubKeys = []string{"https://index.docker.io/v1/", "index.docker.io", "docker.io", "registry-1.docker.io"}

func loadDockerConfig(path string) (dockerConfig, error) {
	if path == "" {
		return dockerConfig{}, nil
	}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return dockerConfig{}, nil
	}
	if err != nil {
		return dockerConfig{}, fmt.Errorf("docker config %s: %w", path, err)
	}
	var f struct {
		Auths       map[string]authEntry `json:"auths"`
		CredsStore  string               `json:"credsStore"`
		CredHelpers map[string]string    `json:"credHelpers"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		return dockerConfig{}, fmt.Errorf("docker config %s: %s", path, describeJSONError(err))
	}
	auths := make(map[string]registry.AuthConfig, len(f.Auths))
	for key, e := range f.Auths {
		a, err := e.config()
		if err != nil {
			return dockerConfig{}, fmt.Errorf("docker config %s: auths entry %q: %w", path, key, err)
		}
		if a != (registry.AuthConfig{}) {
			auths[key] = a
		}
	}
	return dockerConfig{auths: auths, hasHelpers: f.CredsStore != "" || len(f.CredHelpers) > 0}, nil
}

func describeJSONError(err error) string {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		return fmt.Sprintf("invalid JSON at byte %d", syn.Offset)
	case errors.As(err, &typ):
		return fmt.Sprintf("invalid JSON: field %q has the wrong type", typ.Field)
	}
	return "invalid JSON"
}

func registryHost(ref string) (string, error) {
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", err
	}
	return reference.Domain(named), nil
}

func normalizeKey(k string) string {
	k = strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://")
	host, _, _ := strings.Cut(k, "/")
	return host
}

func (c dockerConfig) lookup(host string) (registry.AuthConfig, bool) {
	if slices.Contains(hubKeys[1:], host) {
		for _, key := range hubKeys {
			if e, ok := c.auths[key]; ok {
				return e, true
			}
		}
	}
	for key, e := range c.auths {
		if normalizeKey(key) == host {
			return e, true
		}
	}
	return registry.AuthConfig{}, false
}

func (e authEntry) config() (registry.AuthConfig, error) {
	a := registry.AuthConfig{Username: e.Username, Password: e.Password, IdentityToken: e.IdentityToken}
	if e.Auth != "" {
		raw, err := base64.StdEncoding.DecodeString(e.Auth)
		if err != nil {
			return a, errors.New("auth entry is not valid base64")
		}
		user, pass, ok := strings.Cut(string(raw), ":")
		if !ok {
			return a, errors.New("auth entry is not user:password")
		}
		a.Username, a.Password = user, pass
	}
	return a, nil
}

// registryAuth returns the encoded X-Registry-Auth value for ref, or "" for an anonymous pull;
// helperOnly reports that no auths entry matched but a credential helper is configured.
func (c dockerConfig) registryAuth(ref string) (encoded string, helperOnly bool, err error) {
	host, err := registryHost(ref)
	if err != nil {
		return "", false, fmt.Errorf("parse image reference %q: %w", ref, err)
	}
	e, ok := c.lookup(host)
	if !ok {
		return "", c.hasHelpers, nil
	}
	encoded, err = registry.EncodeAuthConfig(e)
	if err != nil {
		return "", false, fmt.Errorf("registry %s: encode credentials", host)
	}
	return encoded, false, nil
}
