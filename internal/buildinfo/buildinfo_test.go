package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestFromBuildInfo(t *testing.T) {
	tests := []struct {
		name   string
		bi     debug.BuildInfo
		linked string
		want   string
	}{
		{
			name: "release",
			bi: debug.BuildInfo{
				GoVersion: "go1.26.11",
				Main:      debug.Module{Version: "v0.1.0"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "1a2b3c4d5e6f7a8b9c0d"},
					{Key: "vcs.modified", Value: "false"},
				},
			},
			want: "v0.1.0 (commit 1a2b3c4d5e6f, go1.26.11)",
		},
		{
			name: "dirty",
			bi: debug.BuildInfo{
				GoVersion: "go1.26.11",
				Main:      debug.Module{Version: "v0.1.1-0.20260301120000-1a2b3c4d5e6f"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "1a2b3c4d"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: "v0.1.1-0.20260301120000-1a2b3c4d5e6f (commit 1a2b3c4d-dirty, go1.26.11)",
		},
		{
			name: "no vcs",
			bi:   debug.BuildInfo{GoVersion: "go1.26.11"},
			want: "(devel) (go1.26.11)",
		},
		{
			name:   "version from ldflags wins",
			bi:     debug.BuildInfo{GoVersion: "go1.26.11", Main: debug.Module{Version: "(devel)"}},
			linked: "v0.2.0",
			want:   "v0.2.0 (go1.26.11)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fromBuildInfo(&tt.bi, tt.linked).String(); got != tt.want {
				t.Fatalf("String() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRead(t *testing.T) {
	info := Read()
	if info.Version == "" || info.GoVersion == "" {
		t.Fatalf("incomplete info: %+v", info)
	}
}
