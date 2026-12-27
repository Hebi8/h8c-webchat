package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestReadFrom(t *testing.T) {
	cases := []struct {
		name           string
		stampedVersion string
		stampedCommit  string
		bi             *debug.BuildInfo
		want           Info
	}{
		{
			name:           "stamped values win over build info",
			stampedVersion: "v0.2.0",
			stampedCommit:  "abc123def456",
			bi: &debug.BuildInfo{
				Main:     debug.Module{Version: "v0.1.0"},
				Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "999999999999999"}},
			},
			want: Info{Version: "v0.2.0", Commit: "abc123def456"},
		},
		{
			name:           "falls back to debug build info when devel/unknown",
			stampedVersion: "devel",
			stampedCommit:  "unknown",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "v0.3.1"},
				Settings: []debug.BuildSetting{
					{Key: "vcs.revision", Value: "0123456789abcdef1234"},
					{Key: "vcs.modified", Value: "true"},
				},
			},
			want: Info{Version: "v0.3.1", Commit: "0123456789ab-dirty"},
		},
		{
			name:           "ignores (devel) module version",
			stampedVersion: "",
			stampedCommit:  "",
			bi: &debug.BuildInfo{
				Main: debug.Module{Version: "(devel)"},
			},
			want: Info{Version: "devel", Commit: "unknown"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := readFrom(tc.stampedVersion, tc.stampedCommit, tc.bi)
			if got != tc.want {
				t.Fatalf("readFrom() = %+v, want %+v", got, tc.want)
			}
		})
	}
}
