package rules

// Defaults are the rules that come with the program: the standards of the lab
// the program was made for. They are copied to the database once, and can then
// be edited, switched off, deleted, and put back.
func Defaults() []Rule {
	return []Rule{
		{
			ID: "static-ip", Title: "Services have a static IP", Scope: ScopeService, Enabled: true, Builtin: true,
			Check:   `has(service.network_mode) || (has(service.networks) && service.networks.all(n, service.networks[n] != null && has(service.networks[n].ipv4_address)))`,
			Message: "a network of this service has no static ipv4_address",
		},
		{
			ID: "no-ports", Title: "Services publish no ports", Scope: ScopeService, Enabled: true, Builtin: true,
			Check:   `!has(service.ports) || size(service.ports) == 0`,
			Message: "publishes ports: reach it through the reverse proxy instead",
		},
		{
			ID: "no-named-volumes", Title: "No named volumes: bind mounts only", Scope: ScopeService, Enabled: true, Builtin: true,
			Check:   `!has(service.volumes) || service.volumes.all(v, v.type != "volume")`,
			Message: "mounts a named or anonymous volume: use a bind mount",
		},
		{
			ID: "user-1000", Title: "Services run as 1000:1000", Scope: ScopeService, Enabled: true, Builtin: true,
			Check:   `has(service.user) && service.user == "1000:1000"`,
			Message: "does not set user: 1000:1000",
		},
		{
			ID: "yaml-only", Title: "Compose files end in .yaml", Scope: ScopeFiles, Enabled: true, Builtin: true,
			Check:   `files.all(f, !f.endsWith(".yml"))`,
			Message: "a compose file ends in .yml: rename it to .yaml",
		},
		{
			ID: "cap-drop", Title: "Services drop all capabilities", Scope: ScopeService, Enabled: true, Builtin: true,
			Check:   `has(service.cap_drop) && ("ALL" in service.cap_drop || "all" in service.cap_drop)`,
			Message: "does not set cap_drop: [ALL]",
		},
		{
			ID: "log-rotation", Title: "Container logs have a size limit", Scope: ScopeContainer, Enabled: true, Builtin: true,
			Check:   `container.log_driver != "json-file" || "max-size" in container.log_options`,
			Message: "keeps its logs with no size limit: set max-size in its logging, or a default for the host",
		},
	}
}
