package buildinfo

import (
	"runtime/debug"
	"testing"
)

func TestFromToolchain(t *testing.T) {
	info := fromToolchain([]debug.BuildSetting{
		{Key: "GOOS", Value: "linux"},
		{Key: "vcs.revision", Value: "8ef4298"},
		{Key: "vcs.time", Value: "2026-12-19T20:54:51+05:30"},
		{Key: "vcs.modified", Value: "true"},
	})
	if info.Commit != "8ef4298" || !info.Modified {
		t.Errorf("info = %+v", info)
	}
	if info.CommittedAt == nil || info.CommittedAt.Format("15:04 MST") != "15:24 UTC" {
		t.Errorf("committedAt = %v, want it in UTC", info.CommittedAt)
	}
}

func TestUnknownIsEmptyAndNotInvented(t *testing.T) {
	if info := fromToolchain(nil); info != (Info{}) {
		t.Errorf("info = %+v, want nothing", info)
	}
	if parse("yesterday") != nil {
		t.Error("a bad time should be left out")
	}
}
