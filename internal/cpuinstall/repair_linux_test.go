//go:build linux

package cpuinstall

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func assertRemovedReceipt(t *testing.T, f *fixture) {
	t.Helper()
	if e := f.i.verifyRemoved(context.Background()); e != nil {
		t.Fatal("removed state failed verification", e)
	}
	entries, e := os.ReadDir(f.i.root)
	if e != nil || len(entries) != 1 || entries[0].Name() != markerName {
		t.Fatal("removed root is not ownership-only")
	}
	rootInfo, e := os.Stat(f.i.root)
	if e != nil || rootInfo.Mode().Perm() != 0755 {
		t.Fatal("removed root mode")
	}
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	r, e := tree.readReceipt()
	if e != nil || r.State != "removed" || r.Venv || r.Inventory != nil || !f.i.owned(r) {
		t.Fatal("incorrect retained receipt", e)
	}
}

func TestSpaceAdmissionReservesWriteAndFloor(t *testing.T) {
	const checkpoint int64 = 1500786832
	blocks := func(bytes int64) uint64 { return uint64((bytes + 4095) / 4096) }
	cases := []struct {
		name              string
		available         uint64
		block, additional int64
		want              error
	}{
		{"exact-floor", blocks(freeSpaceFloor), 4096, 0, nil},
		{"floor-cannot-cover-next-byte", blocks(freeSpaceFloor), 4096, 1, ErrSpace},
		{"checkpoint-plus-floor", blocks(freeSpaceFloor + checkpoint), 4096, checkpoint, nil},
		{"checkpoint-one-block-short", blocks(freeSpaceFloor+checkpoint) - 1, 4096, checkpoint, ErrSpace},
		{"round-up-one-byte", blocks(freeSpaceFloor) + 1, 4096, 1, nil},
		{"negative", math.MaxUint64, 4096, -1, ErrSpace},
		{"addition-overflow", math.MaxUint64, 4096, math.MaxInt64, ErrSpace},
		{"large-block-no-overflow", 1, math.MaxInt64, math.MaxInt64 - freeSpaceFloor, nil},
		{"available-count-no-overflow", math.MaxUint64, math.MaxInt64, 0, nil},
		{"zero-block", math.MaxUint64, 0, 0, ErrFilesystem},
		{"negative-block", math.MaxUint64, -1, 0, ErrFilesystem},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if e := spaceAdmission(c.available, c.block, c.additional); e != c.want {
				t.Fatal("unexpected space admission", e)
			}
		})
	}
}

func TestInsufficientNextArtifactSpaceDoesNotDownloadIt(t *testing.T) {
	f := newFixture(t)
	checkpoint := f.i.payload.profile.ModelFiles[4]
	f.i.free = func(_ *tree, additional int64) error {
		if additional == checkpoint.Bytes {
			return spaceAdmission(uint64(freeSpaceFloor), 1, additional)
		}
		return nil
	}
	if _, e := f.i.install(context.Background()); e != ErrSpace {
		t.Fatal(e)
	}
	if f.requests != len(f.i.payload.profile.artifacts())-1 || f.venvCalls != 0 {
		t.Fatal("unreserved artifact was downloaded")
	}
	if _, e := os.Lstat(filepath.Join(f.i.root, checkpoint.Target)); !errors.Is(e, os.ErrNotExist) {
		t.Fatal("unreserved artifact published")
	}
}

func TestArtifactAndVenvReservationsIncludeTheirWrites(t *testing.T) {
	f := newFixture(t)
	var reservations []int64
	f.i.free = func(_ *tree, additional int64) error {
		reservations = append(reservations, additional)
		return spaceAdmission(uint64(freeSpaceFloor+venvWriteHeadroom), 1, additional)
	}
	mustInstall(t, f)
	var expected []int64
	for _, a := range f.i.payload.profile.artifacts() {
		expected = append(expected, a.Bytes)
	}
	expected = append(expected, 0, venvWriteHeadroom, 0)
	if !reflect.DeepEqual(reservations, expected) {
		t.Fatal("write reservations do not match installation phases")
	}
}

func TestCachedArtifactsNeedNoRepeatedWriteReservation(t *testing.T) {
	for _, temporary := range []bool{false, true} {
		t.Run(map[bool]string{false: "published", true: "verified-temporary"}[temporary], func(t *testing.T) {
			f := newFixture(t)
			f.failPip = true
			if _, e := f.i.install(context.Background()); e != ErrCommand {
				t.Fatal(e)
			}
			checkpoint := f.i.payload.profile.ModelFiles[4]
			if temporary {
				name := filepath.Join(f.i.root, checkpoint.Target)
				temp := filepath.Join(filepath.Dir(name), "."+filepath.Base(name)+".partial")
				if e := os.Rename(name, temp); e != nil {
					t.Fatal(e)
				}
			}
			before := f.requests
			var reservations []int64
			f.i.free = func(_ *tree, additional int64) error {
				reservations = append(reservations, additional)
				return spaceAdmission(uint64(freeSpaceFloor), 1, additional)
			}
			f.failPip = false
			if _, e := f.i.install(context.Background()); e != ErrSpace {
				t.Fatal(e)
			}
			if f.requests != before || !reflect.DeepEqual(reservations, []int64{0, venvWriteHeadroom}) {
				t.Fatal("cached artifact required disk reservation or download")
			}
			if _, e := os.Stat(filepath.Join(f.i.root, checkpoint.Target)); e != nil {
				t.Fatal("verified cached artifact was not retained", e)
			}
		})
	}
}

func TestVenvHeadroomRefusalPrecedesRecreationAndPip(t *testing.T) {
	f := newFixture(t)
	f.i.free = func(_ *tree, additional int64) error {
		if additional == venvWriteHeadroom {
			return ErrSpace
		}
		return nil
	}
	if _, e := f.i.install(context.Background()); e != ErrSpace {
		t.Fatal(e)
	}
	if f.venvCalls != 0 {
		t.Fatal("venv created without headroom")
	}
	for _, c := range f.commands {
		if slices.Contains(c.args, "pip") {
			t.Fatal("pip ran without headroom")
		}
	}
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	r, e := tree.readReceipt()
	if e != nil || r.State != "incomplete" || !r.Venv {
		t.Fatal("headroom refusal lost incomplete venv ownership")
	}
}

func TestFinalFloorFailureDoesNotPublishCompleteReceipt(t *testing.T) {
	f := newFixture(t)
	floorChecks := 0
	f.i.free = func(_ *tree, additional int64) error {
		if additional == 0 {
			floorChecks++
			if floorChecks == 2 {
				return ErrSpace
			}
		}
		return nil
	}
	if _, e := f.i.install(context.Background()); e != ErrSpace {
		t.Fatal(e)
	}
	if f.venvCalls != 1 {
		t.Fatal("final floor was checked in wrong phase")
	}
	pip := 0
	for _, c := range f.commands {
		if slices.Contains(c.args, "pip") {
			pip++
		}
	}
	if pip != 1 {
		t.Fatal("expected completed pip phase")
	}
	tree, e := f.i.open(false)
	if e != nil {
		t.Fatal(e)
	}
	defer tree.close()
	r, e := tree.readReceipt()
	if e != nil || r.State != "incomplete" || !r.Venv {
		t.Fatal("final floor failure marked complete")
	}
	if e = f.i.verify(context.Background()); e == nil {
		t.Fatal("uncompleted installation verified")
	}
}

func TestRemovedRootCanBeReinstalled(t *testing.T) {
	f := newFixture(t)
	mustInstall(t, f)
	if e := f.i.remove(context.Background()); e != nil {
		t.Fatal(e)
	}
	assertRemovedReceipt(t, f)
	before := f.requests
	if result := mustInstall(t, f); result.Status != "installed" {
		t.Fatal("removed root was not reinstalled")
	}
	if f.requests-before != len(f.i.payload.profile.artifacts()) {
		t.Fatal("incorrect reinstallation downloads")
	}
	if e := f.i.verifyRemoved(context.Background()); e == nil {
		t.Fatal("installed payload considered removed")
	}
	if e := f.i.verify(context.Background()); e != nil {
		t.Fatal(e)
	}
}

func TestRemovalAfterLastChildRetainsOwnershipAcrossInterruption(t *testing.T) {
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "last-child-removed", true: "receipt-update-interrupted"}[partial], func(t *testing.T) {
			f := newFixture(t)
			mustInstall(t, f)
			tree, e := f.i.open(false)
			if e != nil {
				t.Fatal(e)
			}
			r, e := tree.readReceipt()
			if e != nil {
				tree.close()
				t.Fatal(e)
			}
			r.State = "removing"
			if e = tree.writeReceipt(r, false); e != nil {
				tree.close()
				t.Fatal(e)
			}
			if e = tree.removeEntries(context.Background(), r.Inventory, ""); e != nil {
				tree.close()
				t.Fatal(e)
			}
			tree.close()
			if partial {
				if e = os.WriteFile(f.i.root+"/.installation.json.partial", []byte("interrupted receipt write"), 0644); e != nil {
					t.Fatal(e)
				}
			}
			if e = f.i.verifyRemoved(context.Background()); e == nil {
				t.Fatal("removing state prematurely accepted")
			}
			if e = f.i.remove(context.Background()); e != nil {
				t.Fatal(e)
			}
			assertRemovedReceipt(t, f)
			if e = f.i.remove(context.Background()); e != nil {
				t.Fatal(e)
			}
			mustInstall(t, f)
		})
	}
}

func TestVerifyRemovedAbsentAndUnknownEmptyRoot(t *testing.T) {
	f := newFixture(t)
	if e := f.i.verifyRemoved(context.Background()); e != nil {
		t.Fatal("absent root did not verify", e)
	}
	if e := os.Mkdir(f.i.root, 0755); e != nil {
		t.Fatal(e)
	}
	if e := f.i.verifyRemoved(context.Background()); e == nil {
		t.Fatal("unknown empty root considered removed")
	}
	if _, e := f.i.install(context.Background()); e != ErrConflict {
		t.Fatal("unknown empty root adopted", e)
	}
	if e := f.i.remove(context.Background()); e != ErrConflict {
		t.Fatal("unknown empty root removed", e)
	}
}

func TestUnknownOrInvalidRemovedStateIsPreserved(t *testing.T) {
	for _, kind := range []string{"unknown-file", "corrupt-receipt", "venv-flag", "wrong-source-digest", "receipt-mode", "root-mode"} {
		t.Run(kind, func(t *testing.T) {
			f := newFixture(t)
			mustInstall(t, f)
			if e := f.i.remove(context.Background()); e != nil {
				t.Fatal(e)
			}
			before := f.requests
			switch kind {
			case "unknown-file":
				if e := os.WriteFile(f.i.root+"/unknown", []byte("preserve"), 0600); e != nil {
					t.Fatal(e)
				}
			case "corrupt-receipt":
				if e := os.WriteFile(f.i.root+"/"+markerName, []byte("{}"), 0644); e != nil {
					t.Fatal(e)
				}
			case "venv-flag":
				tree, e := f.i.open(false)
				if e != nil {
					t.Fatal(e)
				}
				r, e := tree.readReceipt()
				if e != nil {
					tree.close()
					t.Fatal(e)
				}
				r.Venv = true
				e = tree.writeReceipt(r, false)
				tree.close()
				if e != nil {
					t.Fatal(e)
				}
			case "wrong-source-digest":
				f.i.payload.sourceDigest = digestBytes([]byte("different source"))
			case "receipt-mode":
				if e := os.Chmod(f.i.root+"/"+markerName, 0600); e != nil {
					t.Fatal(e)
				}
			case "root-mode":
				if e := os.Chmod(f.i.root, 0777); e != nil {
					t.Fatal(e)
				}
			}
			if e := f.i.verifyRemoved(context.Background()); e == nil {
				t.Fatal("invalid removed state verified")
			}
			if e := f.i.remove(context.Background()); e == nil {
				t.Fatal("invalid removed state removed")
			}
			if _, e := f.i.install(context.Background()); e == nil {
				t.Fatal("invalid removed state adopted")
			}
			if _, e := os.Lstat(f.i.root); e != nil {
				t.Fatal("invalid root lost")
			}
			if f.requests != before {
				t.Fatal("invalid removed state caused downloads")
			}
			if kind == "unknown-file" {
				name := "unknown"
				b, e := os.ReadFile(f.i.root + "/" + name)
				if e != nil || string(b) != "preserve" {
					t.Fatal("unknown removed entry changed")
				}
			}
		})
	}
}

func TestVerifyRemovedCancellation(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e := f.i.verifyRemoved(ctx); e != ErrCanceled {
		t.Fatal("canceled absence verification", e)
	}
}

func TestOwnedRemovedReceiptTemporaryResumesThroughMutators(t *testing.T) {
	for _, action := range []string{"install", "remove"} {
		for _, kind := range []string{"complete", "partial"} {
			t.Run(action+"/"+kind, func(t *testing.T) {
				f := newFixture(t)
				mustInstall(t, f)
				if e := f.i.remove(context.Background()); e != nil {
					t.Fatal(e)
				}
				raw := []byte(`{"version":1,"profile":`)
				if kind == "complete" {
					var e error
					raw, e = json.Marshal(f.i.newReceipt())
					if e != nil {
						t.Fatal(e)
					}
				}
				name := f.i.root + "/.installation.json.partial"
				if e := os.WriteFile(name, raw, 0644); e != nil {
					t.Fatal(e)
				}
				if e := f.i.verifyRemoved(context.Background()); e == nil {
					t.Fatal("readonly verifier accepted receipt temporary")
				}
				after, e := os.ReadFile(name)
				if e != nil || !reflect.DeepEqual(after, raw) {
					t.Fatal("readonly verifier changed receipt temporary")
				}
				before := f.requests
				if action == "install" {
					mustInstall(t, f)
					if e = f.i.verify(context.Background()); e != nil {
						t.Fatal(e)
					}
					if f.requests-before != len(f.i.payload.profile.artifacts()) {
						t.Fatal("incorrect resumed installation downloads")
					}
				} else {
					if e = f.i.remove(context.Background()); e != nil {
						t.Fatal(e)
					}
					assertRemovedReceipt(t, f)
					if f.requests != before {
						t.Fatal("removal downloaded artifacts")
					}
				}
				if _, e = os.Lstat(name); !errors.Is(e, os.ErrNotExist) {
					t.Fatal("reserved receipt temporary not cleaned")
				}
			})
		}
	}
}

func TestUnsafeRemovedReceiptTemporaryIsPreserved(t *testing.T) {
	for _, action := range []string{"install", "remove"} {
		for _, kind := range []string{"symlink", "hardlink", "writable", "directory"} {
			t.Run(action+"/"+kind, func(t *testing.T) {
				f := newFixture(t)
				mustInstall(t, f)
				if e := f.i.remove(context.Background()); e != nil {
					t.Fatal(e)
				}
				outside := filepath.Join(filepath.Dir(f.i.root), "outside-metadata")
				original := []byte("outside metadata remains")
				if e := os.WriteFile(outside, original, 0600); e != nil {
					t.Fatal(e)
				}
				name := f.i.root + "/.installation.json.partial"
				switch kind {
				case "symlink":
					if e := os.Symlink(outside, name); e != nil {
						t.Fatal(e)
					}
				case "hardlink":
					if e := os.Link(outside, name); e != nil {
						t.Fatal(e)
					}
				case "writable":
					if e := os.WriteFile(name, []byte("unsafe temporary"), 0644); e != nil {
						t.Fatal(e)
					}
					if e := os.Chmod(name, 0666); e != nil {
						t.Fatal(e)
					}
				case "directory":
					if e := os.Mkdir(name, 0755); e != nil {
						t.Fatal(e)
					}
				}
				before := f.requests
				var e error
				if action == "install" {
					_, e = f.i.install(context.Background())
				} else {
					e = f.i.remove(context.Background())
				}
				if e != ErrConflict {
					t.Fatal("unsafe receipt temporary accepted", e)
				}
				if _, e = os.Lstat(name); e != nil {
					t.Fatal("unsafe receipt temporary removed")
				}
				actual, e := os.ReadFile(outside)
				if e != nil || !reflect.DeepEqual(actual, original) {
					t.Fatal("outside metadata changed")
				}
				if f.requests != before {
					t.Fatal("unsafe metadata caused download")
				}
			})
		}
	}
}

func TestVenvHeadroomIsCheckedAfterOwnedIncompleteVenvRemoval(t *testing.T) {
	f := newFixture(t)
	f.failPip = true
	if _, e := f.i.install(context.Background()); e != ErrCommand {
		t.Fatal(e)
	}
	before := f.requests
	headroomChecks := 0
	baselineChecks := 0
	f.i.free = func(_ *tree, additional int64) error {
		if additional == 0 && headroomChecks == 0 {
			baselineChecks++
			if _, e := os.Stat(f.i.root + "/venv/bin/python"); e != nil {
				t.Error("owned incomplete venv removed before baseline admission")
			}
		}
		if additional == venvWriteHeadroom {
			headroomChecks++
			if _, e := os.Lstat(f.i.root + "/venv"); !errors.Is(e, os.ErrNotExist) {
				t.Error("old venv still present at headroom admission")
				return ErrSpace
			}
		}
		return nil
	}
	f.failPip = false
	mustInstall(t, f)
	if baselineChecks != 1 || headroomChecks != 1 || f.venvCalls != 2 || f.requests != before {
		t.Fatal("incorrect incomplete venv recovery order")
	}
}

func TestBaselineFloorFailurePreservesOwnedIncompleteVenv(t *testing.T) {
	f := newFixture(t)
	f.failPip = true
	if _, e := f.i.install(context.Background()); e != ErrCommand {
		t.Fatal(e)
	}
	before, e := os.Stat(f.i.root + "/venv/bin/python")
	if e != nil {
		t.Fatal(e)
	}
	f.i.free = func(_ *tree, additional int64) error {
		if additional != 0 {
			t.Error("headroom requested before baseline admission")
		}
		return ErrSpace
	}
	f.failPip = false
	if _, e = f.i.install(context.Background()); e != ErrSpace {
		t.Fatal(e)
	}
	after, e := os.Stat(f.i.root + "/venv/bin/python")
	if e != nil || !os.SameFile(before, after) {
		t.Fatal("baseline refusal deleted existing venv")
	}
}
