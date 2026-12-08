package obs

import (
	"fmt"
	"os"
	"strings"
)

// SecretFromEnv reads NAME, or the file named by NAME_FILE. Setting both is an error.
func SecretFromEnv(name string) (string, error) {
	value := os.Getenv(name)
	path := os.Getenv(name + "_FILE")
	switch {
	case value != "" && path != "":
		return "", fmt.Errorf("both %s and %s_FILE are set: use one", name, name)
	case path != "":
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read %s_FILE: %w", name, err)
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	return value, nil
}
