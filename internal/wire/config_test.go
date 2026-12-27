package wire

import (
	"reflect"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
)

// A paused sandbox's clock jumps on resume, so nothing in the agent's yamux session may end on a timer.
func TestAgentConfigHasNoShortTimer(t *testing.T) {
	cfg := reflect.ValueOf(AgentConfig()).Elem()
	for i := range cfg.NumField() {
		if d, ok := cfg.Field(i).Interface().(time.Duration); ok && d != 0 && d < time.Hour && cfg.Type().Field(i).Name != "KeepAliveInterval" {
			t.Errorf("%s = %v, want 0 or at least an hour", cfg.Type().Field(i).Name, d)
		}
	}
	if AgentConfig().EnableKeepAlive {
		t.Error("the agent's keepalive is on")
	}
	if err := yamux.VerifyConfig(AgentConfig()); err != nil {
		t.Error(err)
	}
}
