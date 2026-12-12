package node

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

const maxDefaultNodeLen = 63

var selfHostnameMount = regexp.MustCompile(`/containers/([0-9a-f]{64})/hostname /etc/hostname `)

// DefaultNodeName keeps letters, digits, '-' and '_' and turns every other run of characters into one '-'.
func DefaultNodeName(daemon string) string {
	var b strings.Builder
	dash := false
	for _, c := range []byte(daemon) {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			b.WriteByte(c)
			dash = false
		} else if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := b.String()
	if len(name) > maxDefaultNodeLen {
		name = name[:maxDefaultNodeLen]
	}
	if strings.Trim(name, "-") == "" {
		return "node"
	}
	return name
}

func SelfContainerID(mountinfo io.Reader) (string, bool) {
	sc := bufio.NewScanner(mountinfo)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if m := selfHostnameMount.FindStringSubmatch(sc.Text()); m != nil {
			return m[1], true
		}
	}
	return "", false
}

// CheckSingle lets the earliest started sandboxd of a node stay, so two started together do not both exit.
func CheckSingle(selfID, node, defaultNode string, others []driver.NodeService) error {
	i := slices.IndexFunc(others, func(o driver.NodeService) bool { return o.ID == selfID })
	for _, o := range others {
		if o.ID == selfID || o.Kind != "" {
			continue
		}
		other := o.Node
		if other == "" {
			other = defaultNode
		}
		if other != node {
			continue
		}
		if i >= 0 && startedAfter(o, others[i]) {
			continue
		}
		return fmt.Errorf("another sandboxd (container %.12s) is already running for node %q on this Docker daemon: "+
			"run one sandboxd per host with deploy update_config order: stop-first, and use the router to scale across hosts",
			o.ID, node)
	}
	return nil
}

func startedAfter(a, b driver.NodeService) bool {
	if !a.Started.Equal(b.Started) {
		return a.Started.After(b.Started)
	}
	return a.ID > b.ID
}
