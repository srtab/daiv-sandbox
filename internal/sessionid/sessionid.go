package sessionid

import (
	"errors"
	"strings"
)

const (
	containerIDLen = 64
	maxNodeLen     = 63
)

var ErrInvalid = errors.New("sessionid: invalid session id")

func Format(node, containerID string) string {
	return node + "." + containerID
}

// Parse accepts only "<node>.<64 lowercase hex>": Docker would also resolve names and id prefixes.
func Parse(s string) (node, containerID string, err error) {
	node, containerID, ok := strings.Cut(s, ".")
	if !ok || !validNode(node) || !validContainerID(containerID) {
		return "", "", ErrInvalid
	}
	return node, containerID, nil
}

func validNode(s string) bool {
	if s == "" || len(s) > maxNodeLen {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func validContainerID(s string) bool {
	if len(s) != containerIDLen {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
