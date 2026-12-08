// Package buildinfo reports the version of the running binary from the
// information the Go toolchain embeds at build time.
package buildinfo

import (
	"runtime/debug"
	"strings"
)

// version is set with -ldflags "-X .../buildinfo.version=..." where the VCS
// stamp is unavailable, as in the container build.
var version string

// Info describes a build.
type Info struct {
	Version   string `json:"version"`
	Commit    string `json:"commit,omitempty"`
	Modified  bool   `json:"modified,omitempty"`
	GoVersion string `json:"go_version"`
}

// String returns a one-line description, for example
// "v0.1.0 (commit 1a2b3c4d, go1.26.11)".
func (i Info) String() string {
	var b strings.Builder
	b.WriteString(i.Version)
	b.WriteString(" (")
	if i.Commit != "" {
		b.WriteString("commit ")
		b.WriteString(i.Commit)
		if i.Modified {
			b.WriteString("-dirty")
		}
		b.WriteString(", ")
	}
	b.WriteString(i.GoVersion)
	b.WriteString(")")
	return b.String()
}

// Read returns the build information of the current binary.
func Read() Info {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		bi = &debug.BuildInfo{GoVersion: "unknown"}
	}
	return fromBuildInfo(bi, version)
}

func fromBuildInfo(bi *debug.BuildInfo, linked string) Info {
	info := Info{Version: bi.Main.Version, GoVersion: bi.GoVersion}
	if linked != "" {
		info.Version = linked
	}
	if info.Version == "" {
		info.Version = "(devel)"
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			info.Commit = s.Value
			if len(info.Commit) > 12 {
				info.Commit = info.Commit[:12]
			}
		case "vcs.modified":
			info.Modified = s.Value == "true"
		}
	}
	return info
}
