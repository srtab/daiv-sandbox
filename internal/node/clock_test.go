package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckClock(t *testing.T) {
	cases := []struct {
		name, runtime, content, wantSource, wantWarn string
		missing                                      bool
	}{
		{name: "tsc", runtime: "runsc", content: "tsc\n", wantSource: "tsc"},
		{name: "hpet", runtime: "runsc", content: "hpet\n", wantSource: "hpet", wantWarn: `"hpet"`},
		{name: "runc ignores clock", runtime: "runc", content: "hpet", wantSource: "hpet"},
		{name: "missing", runtime: "runsc", missing: true, wantWarn: "cannot read"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "current_clocksource")
			if !tc.missing {
				if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			source, warning := checkClock(path, tc.runtime)
			if source != tc.wantSource {
				t.Errorf("source = %q, want %q", source, tc.wantSource)
			}
			if tc.wantWarn == "" && warning != "" || !strings.Contains(warning, tc.wantWarn) {
				t.Errorf("warning = %q, want it to contain %q", warning, tc.wantWarn)
			}
		})
	}
}
