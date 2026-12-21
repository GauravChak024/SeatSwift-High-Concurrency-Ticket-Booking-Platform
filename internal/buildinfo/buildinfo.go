// Package buildinfo says which code this binary was built from.
package buildinfo

import (
	"runtime/debug"
	"sync"
	"time"
)

// Set by the Dockerfile with -ldflags -X. They stay empty in a plain "go build",
// where the Go toolchain records the commit by itself.
var (
	version     string
	commit      string
	committedAt string
	modified    string
	builtAt     string
)

type Info struct {
	// Version is the git tag, if the commit has one.
	Version string `json:"version,omitempty"`
	// Commit is empty if the build couldn't see the repository.
	Commit      string     `json:"commit,omitempty"`
	CommittedAt *time.Time `json:"committedAt,omitempty"`
	// Modified means the source had changes that aren't in Commit, so Commit
	// alone doesn't describe what is running.
	Modified bool       `json:"modified"`
	BuiltAt  *time.Time `json:"builtAt,omitempty"`
}

// Get returns the same answer for the life of the process.
var Get = sync.OnceValue(func() Info {
	if commit != "" || builtAt != "" {
		return Info{
			Version: version, Commit: commit, CommittedAt: parse(committedAt),
			Modified: modified == "true", BuiltAt: parse(builtAt),
		}
	}
	if build, ok := debug.ReadBuildInfo(); ok {
		return fromToolchain(build.Settings)
	}
	return Info{}
})

func fromToolchain(settings []debug.BuildSetting) (info Info) {
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			info.Commit = s.Value
		case "vcs.time":
			info.CommittedAt = parse(s.Value)
		case "vcs.modified":
			info.Modified = s.Value == "true"
		}
	}
	return info
}

func parse(s string) *time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
