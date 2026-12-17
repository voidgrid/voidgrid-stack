package config

import "testing"

func TestLoadServer(t *testing.T) {
	none := func(string) string { return "" }
	if got, want := LoadServer(none), (Server{ListenAddr: "127.0.0.1:8800", DataDir: "/data"}); got != want {
		t.Errorf("defaults = %+v, want %+v", got, want)
	}
	env := map[string]string{"VGST_LISTEN_ADDR": "0.0.0.0:9000", "VGST_DATA": "/srv/stack"}
	got := LoadServer(func(k string) string { return env[k] })
	if want := (Server{ListenAddr: "0.0.0.0:9000", DataDir: "/srv/stack"}); got != want {
		t.Errorf("from environment = %+v, want %+v", got, want)
	}
}
