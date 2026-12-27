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
			return "", false, fmt.Errorf("read the file that %s_FILE names (it must be a path, not the file's contents): %w", name, cause(err))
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

// cause drops the path from err: it can be a secret set where its path belongs.
func cause(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

func trimLineBreaks(b []byte) string { return strings.TrimRight(string(b), "\r\n") }
