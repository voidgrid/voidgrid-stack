package config

import "testing"

func TestLoadServer(t *testing.T) {
	none := func(string) string { return "" }
	if got, want := LoadServer(none), (Server{ListenAddr: "127.0.0.1:8800", DataDir: "/data", RegisterAddr: "127.0.0.1:8801"}); got != want {
		t.Errorf("defaults = %+v, want %+v", got, want)
	}
	env := map[string]string{"VGST_LISTEN_ADDR": "0.0.0.0:9000", "VGST_DATA": "/srv/stack"}
	got := LoadServer(func(k string) string { return env[k] })
	if want := (Server{ListenAddr: "0.0.0.0:9000", DataDir: "/srv/stack", RegisterAddr: "127.0.0.1:8801"}); got != want {
		t.Errorf("from environment = %+v, want %+v", got, want)
	}
}

func TestLoadAgent(t *testing.T) {
	got := LoadAgent(func(k string) string { return map[string]string{"VGST_SERVER": "s:8801"}[k] })
	if want := (Agent{DataDir: "/data", Server: "s:8801", Listen: ":8802"}); got != want {
		t.Errorf("agent = %+v, want %+v", got, want)
	}
}
