package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"

	"github.com/srtab/daiv-sandbox/internal/driver"
)

// memoryDaemon keeps the containers created on it running, and gives every image name its own id.
func memoryDaemon(t *testing.T) *client.Client {
	t.Helper()
	type created struct {
		*container.Config
		HostConfig *container.HostConfig
	}
	var id string
	var c created
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, path, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch {
		case strings.HasPrefix(path, "images/"):
			reply(w, 200, map[string]string{"Id": "sha256:" + strings.TrimSuffix(strings.TrimPrefix(path, "images/"), "/json")})
		case path == "containers/json":
			list := []container.Summary{}
			if id != "" && strings.Contains(r.URL.Query().Get("filters"), labelNode+"="+c.Labels[labelNode]+`"`) {
				list = append(list, container.Summary{ID: id, ImageID: c.Image, Labels: c.Labels})
			}
			reply(w, 200, list)
		case path == "containers/create":
			c = created{}
			if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
				t.Error(err)
			}
			id += "c"
			reply(w, 201, container.CreateResponse{ID: id})
		case r.Method == http.MethodGet && path == "containers/"+id+"/json":
			reply(w, 200, container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{ID: id, State: &container.State{Running: true}, HostConfig: c.HostConfig},
				Config:            c.Config,
			})
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	cl, err := client.NewClientWithOpts(client.WithHost("tcp://"+srv.Listener.Addr().String()), client.WithVersion("1.45"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cl.Close() })
	return cl
}

// A setting the running dialer was not created with must replace it, or an upgrade keeps the old one.
func TestEveryDialerSettingReplacesTheDialer(t *testing.T) {
	fields := reflect.TypeFor[driver.DialerSpec]()
	for i := range fields.NumField() {
		t.Run(fields.Field(i).Name, func(t *testing.T) {
			d := &Driver{c: memoryDaemon(t)}
			spec := driver.DialerSpec{Image: "img", Node: "node-a", Network: "bridge", LogLevel: "INFO"}
			ensure := func() string {
				id, err := d.EnsureDialer(context.Background(), spec)
				if err != nil {
					t.Fatal(err)
				}
				return id
			}
			first := ensure()
			if again := ensure(); again != first {
				t.Fatal("an unchanged dialer was replaced")
			}
			f := reflect.ValueOf(&spec).Elem().Field(i)
			if f.Kind() != reflect.String {
				t.Fatalf("give this test another value for a %s", f.Type())
			}
			f.SetString("other")
			if ensure() == first {
				t.Fatalf("a dialer created with another %s was kept", fields.Field(i).Name)
			}
		})
	}
}
