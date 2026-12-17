// Package config reads each role's settings from the environment.
package config

// Server is what the server role needs to start.
type Server struct {
	ListenAddr string // where the web UI and API listen
	DataDir    string // holds the database and certificates
	// RegisterAddr is the port agents register on.
	RegisterAddr string
}

// Agent is what the agent role needs.
type Agent struct {
	DataDir string // holds the key and certificates
	Server  string // host:port of the server's registration port
	Token   string // the join token
	Listen  string // where the server will reach this agent
}

// LoadServer reads the settings through getenv, filling in defaults.
func LoadServer(getenv func(string) string) Server {
	or := orDefault(getenv)
	return Server{
		ListenAddr: or("VGST_LISTEN_ADDR", "127.0.0.1:8800"),
		DataDir:    or("VGST_DATA", "/data"),

		RegisterAddr: or("VGST_REGISTER_ADDR", "127.0.0.1:8801"),
	}
}

// LoadAgent reads the agent's settings through getenv.
func LoadAgent(getenv func(string) string) Agent {
	or := orDefault(getenv)
	return Agent{
		DataDir: or("VGST_DATA", "/data"),
		Server:  getenv("VGST_SERVER"),
		Token:   getenv("VGST_TOKEN"),
		Listen:  or("VGST_AGENT_LISTEN", ":8802"),
	}
}

func orDefault(getenv func(string) string) func(key, fallback string) string {
	return func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
}
