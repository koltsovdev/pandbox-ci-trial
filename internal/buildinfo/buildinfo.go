package buildinfo

import "runtime"

var (
	Revision = "unknown"
	Source   = "unknown"
	Version  = "dev"
)

type Info struct {
	Revision string `json:"revision"`
	Source   string `json:"source"`
	Version  string `json:"version"`
	Platform string `json:"platform"`
}

func Current() Info {
	return Info{Revision: Revision, Source: Source, Version: Version, Platform: runtime.GOOS + "/" + runtime.GOARCH}
}
