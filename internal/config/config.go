// Package config reads the server's settings from the environment.
package config

// Server is what the server role needs to start.
type Server struct {
	ListenAddr string // where the web UI and API listen
	DataDir    string // holds the database
}

// LoadServer reads the settings through getenv, filling in defaults.
func LoadServer(getenv func(string) string) Server {
	or := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	return Server{
		ListenAddr: or("VGST_LISTEN_ADDR", "127.0.0.1:8800"),
		DataDir:    or("VGST_DATA", "/data"),
	}
}
