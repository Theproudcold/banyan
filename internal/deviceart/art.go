// Package deviceart shares the console illustrations with the native desktop client.
package deviceart

import _ "embed"

var (
	//go:embed desktop.svg
	Desktop string
	//go:embed server.svg
	Server string
	//go:embed laptop.svg
	Laptop string
	//go:embed gpu.svg
	GPU string
	//go:embed mini.svg
	Mini string
	//go:embed grove.svg
	Grove string
)
