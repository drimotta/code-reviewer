module softwares.drimotta.dev/code-reviewer

go 1.27.5

require (
	github.com/google/uuid v1.6.0
	github.com/spf13/cobra v1.10.2
	softwares.drimotta.dev/llm-connector v0.1.3
)

require (
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	github.com/spf13/pflag v1.0.9 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

replace softwares.drimotta.dev/llm-connector => ../../llm-connector/src
