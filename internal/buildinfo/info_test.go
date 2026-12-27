package buildinfo

import (
	"runtime/debug"
	"testing"
)

const testRevisionOne = "0123456789abcdef0123456789abcdef01234567"
const testRevisionTwo = "89abcdef0123456789abcdef0123456789abcdef"

func TestCurrentRecoversCleanRevisionFromGoVCSSettings(t *testing.T) {
	original := readBuildInfo
	readBuildInfo = func() (*debug.BuildInfo, bool) {
		return &debug.BuildInfo{Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: testRevisionOne},
			{Key: "vcs.modified", Value: "false"},
		}}, true
	}
	t.Cleanup(func() { readBuildInfo = original })

	info := Current("dev", "none", "unknown", "unknown")
	provenance := info.SourceProvenance()
	if provenance.Revision != testRevisionOne || provenance.State != SourceStateClean || !provenance.Trusted() {
		t.Fatalf("Current() provenance = %+v, want clean VCS revision", provenance)
	}
}

func TestCurrentRejectsModifiedOrConflictingProvenance(t *testing.T) {
	tests := []struct {
		name           string
		commit         string
		sourceModified string
		buildSettings  []debug.BuildSetting
		wantState      SourceState
		wantTrusted    bool
		wantRevision   string
	}{
		{
			name:           "modified direct Go build",
			commit:         "none",
			sourceModified: "unknown",
			buildSettings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: testRevisionOne},
				{Key: "vcs.modified", Value: "true"},
			},
			wantState:    SourceStateModified,
			wantTrusted:  false,
			wantRevision: testRevisionOne,
		},
		{
			name:           "explicit dirty packaged build",
			commit:         testRevisionOne,
			sourceModified: "true",
			wantState:      SourceStateModified,
			wantTrusted:    false,
			wantRevision:   testRevisionOne,
		},
		{
			name:           "unknown revision",
			commit:         "none",
			sourceModified: "unknown",
			wantState:      SourceStateUnknown,
			wantTrusted:    false,
		},
		{
			name:           "conflicting explicit and Go revisions",
			commit:         testRevisionOne,
			sourceModified: "false",
			buildSettings: []debug.BuildSetting{
				{Key: "vcs.revision", Value: testRevisionTwo},
				{Key: "vcs.modified", Value: "false"},
			},
			wantState:   SourceStateUnknown,
			wantTrusted: false,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			original := readBuildInfo
			readBuildInfo = func() (*debug.BuildInfo, bool) {
				if test.buildSettings == nil {
					return nil, false
				}
				return &debug.BuildInfo{Settings: test.buildSettings}, true
			}
			t.Cleanup(func() { readBuildInfo = original })

			provenance := Current("dev", test.commit, "ignored", test.sourceModified).SourceProvenance()
			if provenance.State != test.wantState || provenance.Trusted() != test.wantTrusted ||
				provenance.Revision != test.wantRevision {
				t.Fatalf("Current() provenance = %+v, want state %q revision %q trusted %t",
					provenance, test.wantState, test.wantRevision, test.wantTrusted)
			}
		})
	}
}

func TestNewWithProvenanceRejectsIncompleteRevision(t *testing.T) {
	info := NewWithProvenance("v1", "short", "unknown", "deadbeef", SourceStateClean)
	if provenance := info.SourceProvenance(); provenance.State != SourceStateUnknown || provenance.Revision != "" || provenance.Trusted() {
		t.Fatalf("NewWithProvenance() provenance = %+v, want unknown provenance", provenance)
	}
}
