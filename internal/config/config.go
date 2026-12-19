// Package config reads each role's settings from the environment.
package config

import "strings"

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

	DockerSocket string
	StackDirs    []string // where the stacks live, at the same paths as on the host
}

// LoadServer reads the settings through getenv, filling in defaults.
func LoadServer(getenv func(string) string) Server {
	or := orDefault(getenv)
	return Server{
		ListenAddr: or("VGSTACK_LISTEN_ADDR", "127.0.0.1:8800"),
		DataDir:    or("VGSTACK_DATA", "/data"),

		RegisterAddr: or("VGSTACK_REGISTER_ADDR", "127.0.0.1:8801"),
	}
}

// LoadAgent reads the agent's settings through getenv.
func LoadAgent(getenv func(string) string) Agent {
	or := orDefault(getenv)
	var dirs []string
	for _, d := range strings.Split(getenv("VGSTACK_STACK_DIRS"), ",") {
		if d = strings.TrimSpace(d); d != "" {
			dirs = append(dirs, d)
		}
	}
	return Agent{
		DataDir: or("VGSTACK_DATA", "/data"),
		Server:  getenv("VGSTACK_SERVER"),
		Token:   getenv("VGSTACK_TOKEN"),
		Listen:  or("VGSTACK_AGENT_LISTEN", ":8802"),

		DockerSocket: or("VGSTACK_DOCKER_SOCKET", "/var/run/docker.sock"),
		StackDirs:    dirs,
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
