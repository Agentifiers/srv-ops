module github.com/Agentifiers/srv-ops/srv-openbot

go 1.27.3

require (
	github.com/Agentifiers/srv-ops/pkg/srv v0.0.0
	github.com/BurntSushi/toml v1.6.0
	gopkg.in/yaml.v3 v3.0.1
)

replace github.com/Agentifiers/srv-ops/pkg/srv => ../pkg/srv
