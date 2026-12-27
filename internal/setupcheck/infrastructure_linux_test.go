//go:build linux

package setupcheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/iccprofile"
	"golang.org/x/sys/unix"
)

func TestFixedInfrastructureCommandsAreClosed(t *testing.T) {
	name, args, ok := fixedInfrastructureCommand(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: "postgresql-16"})
	if !ok || name != dpkgQueryCommand || strings.Join(args, "\x00") != "--show\x00--showformat=${db:Status-Status}\\t${Version}\\n\x00--\x00postgresql-16" {
		t.Fatalf("dpkg command = %q %#v %v", name, args, ok)
	}
	if _, _, ok := fixedInfrastructureCommand(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: "$(private)"}); ok {
		t.Fatal("untrusted package request was accepted")
	}
	if _, _, ok := fixedInfrastructureCommand(infrastructureRequest{kind: infrastructureSystemctlShow, unit: "private.service"}); ok {
		t.Fatal("untrusted systemctl request was accepted")
	}
	if _, _, ok := fixedInfrastructureCommand(infrastructureRequest{kind: infrastructureSystemdAnalyzeVerify, unitPaths: []string{"/private/not-a-carlina-unit.service"}}); ok {
		t.Fatal("untrusted unit path request was accepted")
	}
	if !expectedDPKGPackageAbsent(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: "postgresql-16"}, 1, true) ||
		expectedDPKGPackageAbsent(infrastructureRequest{kind: infrastructureDPKGQuery, packageID: "postgresql-16"}, 1, false) ||
		expectedDPKGPackageAbsent(infrastructureRequest{kind: infrastructureAPTPackagePolicy, packageID: "postgresql-16"}, 1, true) {
		t.Fatal("dpkg absent classification was not exact")
	}
	name, args, ok = fixedInfrastructureCommand(infrastructureRequest{kind: infrastructureSystemctlShow, unit: requiredCarlinaUnits[0]})
	if !ok || name != systemctlCommand || strings.Join(args, "\x00") != "--no-pager\x00show\x00--property=LoadState,ActiveState,SubState,UnitFileState,FragmentPath,DropInPaths\x00"+requiredCarlinaUnits[0] {
		t.Fatalf("systemctl command = %q %#v %v", name, args, ok)
	}
}

func TestInfrastructureBoundedOutput(t *testing.T) {
	output := newInfrastructureBoundedOutput(3)
	if _, err := output.Write([]byte("four")); err != nil || !output.Truncated() || string(output.Bytes()) != "fou" {
		t.Fatalf("bounded output = %q %v %v", output.Bytes(), output.Truncated(), err)
	}
}

func TestLinuxRuntimeContentRejectsUnsafeAndOversizedTargets(t *testing.T) {
	directory := t.TempDir()
	observer := linuxUnitFileObserver{}
	expected := []byte{}

	symlink := filepath.Join(directory, "unit-symlink")
	if err := os.Symlink("target", symlink); err != nil {
		t.Fatal(err)
	}
	if matches, err := observer.inspectRuntimeContent(symlink, expected, 0o600); err != nil || matches {
		t.Fatalf("symlink content = %v, %v", matches, err)
	}

	fifo := filepath.Join(directory, "unit-fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	if matches, err := observer.inspectRuntimeContent(fifo, expected, 0o600); err != nil || matches {
		t.Fatalf("FIFO content = %v, %v", matches, err)
	}

	regular := filepath.Join(directory, "unit-oversized")
	if err := os.WriteFile(regular, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	overSized := make([]byte, maxCarlinaRuntimeFileBytes+1)
	if matches, err := observer.inspectRuntimeContent(regular, overSized, 0o600); err != nil || matches {
		t.Fatalf("oversized content = %v, %v", matches, err)
	}

	wrongMetadata := filepath.Join(directory, "runtime-wrong-metadata")
	if err := os.WriteFile(wrongMetadata, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if matches, err := observer.inspectRuntimeContent(wrongMetadata, expected, 0o600); err != nil || matches {
		t.Fatalf("wrong metadata content = %v, %v", matches, err)
	}
}

func TestUnitFileMetadataMatchesOnlyProtectedRegularFile(t *testing.T) {
	for _, test := range []struct {
		name          string
		ancestorsSafe bool
		kind          NodeKind
		uid, gid      int
		mode          uint32
		want          bool
	}{
		{name: "exact", ancestorsSafe: true, kind: NodeFile, mode: 0o644, want: true},
		{name: "unsafe ancestor", kind: NodeFile, mode: 0o644},
		{name: "symlink", ancestorsSafe: true, kind: NodeSymlink, mode: 0o644},
		{name: "service owner", ancestorsSafe: true, kind: NodeFile, uid: 100, gid: 100, mode: 0o644},
		{name: "group writable", ancestorsSafe: true, kind: NodeFile, mode: 0o664},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := unitFileMetadataMatches(test.ancestorsSafe, test.kind, test.uid, test.gid, test.mode); got != test.want {
				t.Fatalf("unitFileMetadataMatches() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestLinuxSystemICCProfileObserverAcceptsCanonicalPackageProfile(t *testing.T) {
	canonical := sharedSystemICCProfileCandidate(t)
	if _, err := os.Stat(canonical); err != nil {
		t.Skipf("canonical package ICC profile unavailable: %v", err)
	}
	valid, err := inspectSystemICCProfileCandidates([]string{canonical})
	if err != nil || !valid {
		t.Fatalf("canonical package ICC profile = %v, %v", valid, err)
	}
}

func TestLinuxSystemICCProfileObserverFailsClosedForKnownInvalidCandidates(t *testing.T) {
	directory := t.TempDir()
	missing := filepath.Join("/usr/share/color/icc", ".carlina-gallery-missing-"+strings.ReplaceAll(t.Name(), "/", "-")+".icc")
	invalid := filepath.Join(directory, "invalid.icc")
	if err := os.WriteFile(invalid, []byte("invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	if valid, err := inspectSystemICCProfileCandidates([]string{missing}); err != nil || valid {
		t.Fatalf("missing ICC candidates = %v, %v", valid, err)
	}
	canonical := sharedSystemICCProfileCandidate(t)
	if _, err := os.Stat(canonical); err == nil {
		if valid, err := inspectSystemICCProfileCandidates([]string{missing, canonical}); err != nil || !valid {
			t.Fatalf("fallback after missing ICC candidate = %v, %v", valid, err)
		}
		if valid, err := inspectSystemICCProfileCandidates([]string{invalid, canonical}); err != nil || valid {
			t.Fatalf("first invalid ICC candidate = %v, %v", valid, err)
		}
	}

	symlink := filepath.Join(directory, "symlink.icc")
	if err := os.Symlink(canonical, symlink); err != nil {
		t.Fatal(err)
	}
	if valid, err := inspectSystemICCProfileCandidates([]string{symlink}); err != nil || valid {
		t.Fatalf("symlink ICC candidate = %v, %v", valid, err)
	}

	fifo := filepath.Join(directory, "fifo.icc")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	if valid, err := inspectSystemICCProfileCandidates([]string{fifo}); err != nil || valid {
		t.Fatalf("special ICC candidate = %v, %v", valid, err)
	}

	unsafeDirectory := filepath.Join(directory, "unsafe")
	if err := os.Mkdir(unsafeDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	unsafeCandidate := filepath.Join(unsafeDirectory, "sRGB.icc")
	if err := os.WriteFile(unsafeCandidate, []byte("invalid"), 0o644); err != nil {
		t.Fatal(err)
	}
	if valid, err := inspectSystemICCProfileCandidates([]string{unsafeCandidate}); err != nil || valid {
		t.Fatalf("unsafe-ancestor ICC candidate = %v, %v", valid, err)
	}
}

const sharedSystemICCProfilePath = "/usr/share/color/icc/sRGB.icc"

func sharedSystemICCProfileCandidate(t *testing.T) string {
	t.Helper()
	candidates := iccprofile.SystemCandidates()
	if len(candidates) <= 2 || candidates[2] != sharedSystemICCProfilePath {
		t.Fatalf("shared ICC candidate = %#v, want %q at index 2", candidates, sharedSystemICCProfilePath)
	}
	return candidates[2]
}

func TestSystemICCProfileMetadataMatchesOnlyPackageFileShape(t *testing.T) {
	for _, test := range []struct {
		name          string
		ancestorsSafe bool
		kind          NodeKind
		identity      treeFileIdentity
		want          bool
	}{
		{name: "exact", ancestorsSafe: true, kind: NodeUnknown, identity: treeFileIdentity{kind: NodeFile, uid: 0, gid: 0, mode: 0o644}, want: true},
		{name: "unsafe ancestors", kind: NodeUnknown, identity: treeFileIdentity{kind: NodeFile, uid: 0, gid: 0, mode: 0o644}},
		{name: "wrong final kind", ancestorsSafe: true, kind: NodeUnknown, identity: treeFileIdentity{kind: NodeSpecial, uid: 0, gid: 0, mode: 0o644}},
		{name: "wrong owner", ancestorsSafe: true, kind: NodeUnknown, identity: treeFileIdentity{kind: NodeFile, uid: 1000, gid: 1000, mode: 0o644}},
		{name: "wrong mode", ancestorsSafe: true, kind: NodeUnknown, identity: treeFileIdentity{kind: NodeFile, uid: 0, gid: 0, mode: 0o664}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := systemICCProfileMetadataMatches(test.ancestorsSafe, test.kind, test.identity); got != test.want {
				t.Fatalf("systemICCProfileMetadataMatches() = %v, want %v", got, test.want)
			}
		})
	}
}
