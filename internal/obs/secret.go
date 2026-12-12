package obs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var SecretsDir = "/run/secrets"

// Lookup reads NAME, else the file named by NAME_FILE, else SecretsDir/<lower-case NAME>.
// Setting both NAME and NAME_FILE is an error. File contents lose trailing line breaks.
func Lookup(name string) (value string, found bool, err error) {
	value = os.Getenv(name)
	path := os.Getenv(name + "_FILE")
	switch {
	case value != "" && path != "":
		return "", false, fmt.Errorf("both %s and %s_FILE are set: use one", name, name)
	case value != "":
		return value, true, nil
	case path != "":
		b, err := os.ReadFile(path)
		if err != nil {
			return "", false, fmt.Errorf("read %s_FILE: %w", name, err)
		}
		return trimLineBreaks(b), true, nil
	}
	path = filepath.Join(SecretsDir, strings.ToLower(name))
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read %s: %w", path, err)
	}
	return trimLineBreaks(b), true, nil
}

func trimLineBreaks(b []byte) string { return strings.TrimRight(string(b), "\r\n") }
