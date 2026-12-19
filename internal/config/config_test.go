package config

import (
	"reflect"
	"testing"
)

func TestLoadServer(t *testing.T) {
	none := func(string) string { return "" }
	if got, want := LoadServer(none), (Server{ListenAddr: "127.0.0.1:8800", DataDir: "/data", RegisterAddr: "127.0.0.1:8801"}); got != want {
		t.Errorf("defaults = %+v, want %+v", got, want)
	}
	env := map[string]string{"VGSTACK_LISTEN_ADDR": "0.0.0.0:9000", "VGSTACK_DATA": "/srv/stack"}
	got := LoadServer(func(k string) string { return env[k] })
	if want := (Server{ListenAddr: "0.0.0.0:9000", DataDir: "/srv/stack", RegisterAddr: "127.0.0.1:8801"}); got != want {
		t.Errorf("from environment = %+v, want %+v", got, want)
	}
}

func TestLoadAgent(t *testing.T) {
	env := map[string]string{"VGSTACK_SERVER": "s:8801", "VGSTACK_STACK_DIRS": " /srv/a, ,/srv/b "}
	got := LoadAgent(func(k string) string { return env[k] })
	want := Agent{
		DataDir: "/data", Server: "s:8801", Listen: ":8802",
		DockerSocket: "/var/run/docker.sock", StackDirs: []string{"/srv/a", "/srv/b"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("agent = %+v, want %+v", got, want)
	}
}
