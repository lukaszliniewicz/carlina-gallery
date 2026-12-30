//go:build integration

package source_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/nextcloud"
	"github.com/lukaszliniewicz/carlina-gallery/internal/source"
	"github.com/lukaszliniewicz/carlina-gallery/internal/testdb"
)

// An invented tree of photos goes through random events, between scans and
// during them: files and folders move, swap names, are edited, replaced,
// uploaded, deleted and restored. Drives and Nextcloud go away and come back,
// folders cannot be read, Nextcloud leaves something out of an answer, and the
// worker is killed before or after any transaction. After every scan, a photo whose file exists is there and is the
// same photo. When everything has calmed down, the database equals the tree, and
// another scan writes nothing but the row of the source.
//
// CARLINA_SCAN_SEEDS=1000-1999 tries other events than the usual ones.
func TestScansOfAnInventedTree(t *testing.T) {
	first, last := 1, 30
	if seeds := os.Getenv("CARLINA_SCAN_SEEDS"); seeds != "" {
		if _, err := fmt.Sscanf(seeds, "%d-%d", &first, &last); err != nil {
			t.Fatalf("CARLINA_SCAN_SEEDS: %v", err)
		}
	}
	source.WriteLessPerTransaction(t, 3)
	for seed := first; seed <= last; seed++ {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			tree := newInventedTree(t, uint64(seed))
			for range 4 {
				tree.mkdir()
			}
			for range 15 {
				tree.put()
			}
			tree.settle()
			for range 25 {
				for range 1 + tree.random.IntN(4) {
					tree.event(false)
				}
				if tree.random.IntN(3) == 0 && tree.reachable() {
					tree.settle()
				} else {
					tree.disturbedScan()
				}
			}
			tree.comeBack()
			tree.settle()
			before := tree.g.rows(t)
			tree.scan()
			if after := tree.g.rows(t); after != before {
				t.Fatalf("a scan without changes wrote something:\n%s\ninstead of\n%s", after, before)
			}
		})
	}
}

// inventedFile is a file and what is expected of its photo.
type inventedFile struct {
	path    string
	content string
	age     int
	// photo is the ID that the file has to keep, once a scan has found it.
	photo string
	// seen: a scan has found the file since it is there, so that its photo must
	// not disappear.
	seen bool
	// recognised: it is the same file as at the last quiet scan, and not another
	// one with the same name.
	recognised bool
	// moved: it was in another place at the last quiet scan, and edited: it had
	// other content.
	moved, edited bool
	// hidden: it has moved to a folder that nobody could read since then. Another
	// file at its old place may have become its photo.
	hidden bool
	// overtaken counts how often the file moved while a scan was under way, or was
	// left out of an answer. Twice in a row can hide it for a moment.
	overtaken int
	// restore takes the file out of the trash of Nextcloud.
	restore func()
}

type inventedTree struct {
	t      *testing.T
	g      *gallery
	random *rand.Rand
	// where is "" for a folder on the server and "cloud:" for one in Nextcloud.
	where    string
	sourceID string
	files    map[string]*inventedFile
	folders  map[string]bool
	deleted  []*inventedFile // files that can come back from the trash or a backup
	trashed  []*inventedFile // files in the trash of the gallery
	history  []string
	count    int

	away      bool
	forbidden string // a folder that cannot be read
	killer    *killer
	busy      bool // an event happens during a scan

	known map[string]bool // folders that are where the last quiet scan saw them
	// Two answers have to agree, so there is one bad one between two quiet scans.
	badAnswer, hadBadAnswer bool
}

func newInventedTree(t *testing.T, seed uint64) *inventedTree {
	t.Helper()
	killer := &killer{}
	config, err := pgxpool.ParseConfig(testdb.URL(t))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = killer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	g := newGalleryIn(t, pool)
	tree := &inventedTree{t: t, g: g, random: rand.New(rand.NewPCG(seed, 0)), sourceID: g.server, killer: killer,
		files: make(map[string]*inventedFile), folders: make(map[string]bool)}
	if seed%2 == 0 {
		tree.where, tree.sourceID = "cloud:", g.nextcloud
	}
	g.exec(t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() + interval '1 year' WHERE source_binding_id <> $1::uuid`, tree.sourceID)
	g.cloud.Fault, g.cloud.LeaveOut = tree.request, tree.leaveOut
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("this happened:\n%s", strings.Join(tree.history, "\n"))
		}
	})
	return tree
}

func (tree *inventedTree) note(format string, arguments ...any) {
	line := fmt.Sprintf(format, arguments...)
	if tree.busy {
		line = "    during the scan: " + line
	}
	tree.history = append(tree.history, line)
}

func (tree *inventedTree) reachable() bool { return !tree.away && tree.forbidden == "" }

// request is asked before everything that Nextcloud answers.
func (tree *inventedTree) request(request, name string) error {
	if tree.busy {
		return nil // an upload looks for its own file
	}
	tree.badAnswer = false
	if tree.killer.disturb != nil && tree.random.IntN(3) == 0 {
		tree.killer.disturb()
	}
	if tree.away {
		return errors.New("503 Service Unavailable")
	}
	if tree.forbidden != "" && request == "list" && strings.HasPrefix(name+"/", cloudFolder+tree.forbidden+"/") {
		return nextcloud.ErrDAVForbidden
	}
	if request == "list" && tree.killer.disturb != nil && !tree.hadBadAnswer && tree.random.IntN(6) == 0 {
		tree.badAnswer, tree.hadBadAnswer = true, true
	}
	return nil
}

// leaveOut drops some of what the gallery knows from a bad answer. Something new
// in it would stay unknown until the folder changes again.
func (tree *inventedTree) leaveOut(name string) bool {
	name = strings.TrimPrefix(name, cloudFolder)
	file := tree.files[name]
	if !tree.badAnswer || !(tree.known[name] || (file != nil && file.seen && file.recognised && !file.moved)) || tree.random.IntN(2) == 0 {
		return false
	}
	tree.note("    Nextcloud leaves out %s", name)
	for _, file := range tree.files {
		if strings.HasPrefix(file.path+"/", name+"/") {
			file.overtaken++
		}
	}
	return true
}

// Places. A path begins with a slash and is relative to the chosen folder.

func (tree *inventedTree) onDisk(name string) string {
	return filepath.Join(tree.g.folder, filepath.FromSlash(name))
}

func (tree *inventedTree) anyFolder() string {
	folders := append([]string{""}, slices.Sorted(maps.Keys(tree.folders))...)
	return folders[tree.random.IntN(len(folders))]
}

func (tree *inventedTree) anyFile(suitable func(*inventedFile) bool) *inventedFile {
	var files []*inventedFile
	for _, name := range slices.Sorted(maps.Keys(tree.files)) {
		if suitable == nil || suitable(tree.files[name]) {
			files = append(files, tree.files[name])
		}
	}
	if len(files) == 0 {
		return nil
	}
	return files[tree.random.IntN(len(files))]
}

// freeName is a path that nothing has. There are few names, so that they are
// used again.
func (tree *inventedTree) freeName(folder string) string {
	for number := tree.random.IntN(4); ; number++ {
		name := fmt.Sprintf("%s/IMG_%d.jpg", folder, number)
		if tree.files[name] == nil {
			return name
		}
	}
}

// Changes of the tree.

func (tree *inventedTree) must(err error) {
	tree.t.Helper()
	if err != nil {
		tree.t.Fatal(err)
	}
}

func (tree *inventedTree) write(file *inventedFile) {
	tree.count++
	file.edited = true
	file.content, file.age = strings.Repeat("x", 1+tree.random.IntN(9)), tree.count
	tree.g.save(tree.t, tree.where+strings.TrimPrefix(file.path, "/"), file.content, file.age)
}

func (tree *inventedTree) put() {
	file := &inventedFile{path: tree.freeName(tree.anyFolder())}
	tree.write(file)
	tree.files[file.path] = file
	tree.note("new file %s", file.path)
}

func (tree *inventedTree) edit() {
	if file := tree.anyFile(nil); file != nil {
		tree.write(file)
		if tree.where == "" && !file.seen {
			file.photo = "" // it was restored, and nothing else tells what it was
		}
		tree.note("edit %s", file.path)
	}
}

// replace saves a file like programs that write another one and give it the name.
func (tree *inventedTree) replace() {
	file := tree.anyFile(nil)
	if file == nil {
		return
	}
	tree.discard(file.path)
	tree.write(file)
	tree.otherFile(file)
	if !file.seen {
		file.photo = "" // it was restored, and then replaced before a scan
	}
	tree.note("replace %s", file.path)
}

// otherFile: another file is in the place of one that a scan may know. It is the
// same photo if the scan can know that place.
func (tree *inventedTree) otherFile(file *inventedFile) {
	if file.moved || tree.busy {
		file.photo, file.seen = "", false
	}
	file.recognised = false
}

func (tree *inventedTree) discard(name string) (restore func()) {
	if tree.where != "" {
		return tree.g.cloud.Remove(cloudFolder + name)
	}
	tree.must(os.RemoveAll(tree.onDisk(name)))
	return nil
}

func (tree *inventedTree) rename(from, to string) {
	if tree.where != "" {
		tree.g.cloud.Move(cloudFolder+from, cloudFolder+to)
		return
	}
	tree.must(os.Rename(tree.onDisk(from), tree.onDisk(to)))
}

// moveTo records that a file has another path.
func (tree *inventedTree) moveTo(file *inventedFile, name string) {
	delete(tree.files, file.path)
	file.path, file.moved = name, true
	if !file.recognised {
		file.photo, file.seen = "", false
	}
	if tree.busy {
		file.overtaken++
	}
}

func (tree *inventedTree) moveFile() {
	file := tree.anyFile(nil)
	if file == nil {
		return
	}
	name := tree.freeName(tree.anyFolder())
	if target := tree.anyFile(nil); target != file && file.recognised && tree.random.IntN(4) == 0 {
		name = target.path
	}
	tree.note("move %s to %s", file.path, name)
	tree.rename(file.path, name)
	tree.moveTo(file, name)
	tree.files[name] = file
}

func (tree *inventedTree) swap() {
	first, second := tree.anyFile(nil), tree.anyFile(nil)
	if first == second {
		return
	}
	tree.note("swap %s and %s", first.path, second.path)
	tree.rename(first.path, "/swap")
	tree.rename(second.path, first.path)
	tree.rename("/swap", second.path)
	one, other := first.path, second.path
	tree.moveTo(first, other)
	tree.moveTo(second, one)
	tree.files[one], tree.files[other] = second, first
}

func (tree *inventedTree) mkdir() {
	folder := fmt.Sprintf("%s/folder%d", tree.anyFolder(), tree.random.IntN(3))
	if tree.folders[folder] || strings.Count(folder, "/") > 3 {
		return
	}
	tree.note("new folder %s", folder)
	tree.folders[folder] = true
	if tree.where != "" {
		tree.g.cloud.Mkdir(cloudFolder + folder)
	} else {
		tree.must(os.Mkdir(tree.onDisk(folder), 0o700))
	}
}

func (tree *inventedTree) moveFolder() {
	from := tree.anyFolder()
	to := fmt.Sprintf("%s/folder%d", tree.anyFolder(), tree.random.IntN(3))
	if from == "" || tree.folders[to] || strings.HasPrefix(to+"/", from+"/") {
		return
	}
	tree.note("move the folder %s to %s", from, to)
	tree.rename(from, to)
	tree.forgetFolder(from)
	for _, folder := range slices.Collect(maps.Keys(tree.folders)) {
		if inside, found := strings.CutPrefix(folder+"/", from+"/"); found {
			delete(tree.folders, folder)
			tree.folders[strings.TrimSuffix(to+"/"+inside, "/")] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(tree.files)) {
		if inside, found := strings.CutPrefix(name, from+"/"); found {
			file := tree.files[name]
			tree.moveTo(file, to+"/"+inside)
			tree.files[file.path] = file
		}
	}
}

func (tree *inventedTree) forgetFolder(folder string) {
	maps.DeleteFunc(tree.known, func(name string, _ bool) bool { return strings.HasPrefix(name+"/", folder+"/") })
}

func (tree *inventedTree) removeFile() {
	if file := tree.anyFile(nil); file != nil {
		tree.note("delete %s", file.path)
		file.restore = tree.discard(file.path)
		if !file.recognised || (tree.where == "" && file.edited) {
			file.photo = "" // no scan knows what is deleted here
		}
		delete(tree.files, file.path)
		tree.deleted = append(tree.deleted, file)
	}
}

func (tree *inventedTree) removeFolder() {
	folder := tree.anyFolder()
	if folder == "" {
		return
	}
	tree.note("delete the folder %s", folder)
	tree.discard(folder)
	tree.forgetFolder(folder)
	maps.DeleteFunc(tree.folders, func(name string, _ bool) bool { return strings.HasPrefix(name+"/", folder+"/") })
	maps.DeleteFunc(tree.files, func(name string, _ *inventedFile) bool { return strings.HasPrefix(name, folder+"/") })
}

// restore takes a file from the trash of Nextcloud, or from a backup.
func (tree *inventedTree) restore() {
	if len(tree.deleted) == 0 {
		return
	}
	file := tree.deleted[len(tree.deleted)-1]
	tree.deleted = tree.deleted[:len(tree.deleted)-1]
	folder := path.Dir(file.path)
	if tree.files[file.path] != nil || (folder != "/" && !tree.folders[folder]) {
		return
	}
	tree.note("restore %s", file.path)
	file.seen = false
	if tree.where != "" {
		file.restore()
	} else {
		tree.g.save(tree.t, strings.TrimPrefix(file.path, "/"), file.content, file.age)
		tree.otherFile(file)
	}
	tree.files[file.path] = file
}

// upload adds a file through the gallery, which knows it at once.
func (tree *inventedTree) upload() {
	if tree.where == "" || !tree.reachable() {
		return
	}
	folder := tree.anyFolder()
	file := &inventedFile{path: tree.freeName(folder)}
	tree.note("upload %s", file.path)
	busy := tree.busy
	tree.busy = true
	defer func() { tree.busy = busy }()
	tree.write(file)
	file.photo = tree.g.recordUpload(tree.t, folder, path.Base(file.path))
	file.seen, file.recognised = true, true
	tree.files[file.path] = file
}

// trash moves a photo to the trash in the gallery, and untrash takes it out.
// What is in there concerns no scan, even if somebody restores the file.
func (tree *inventedTree) trash() {
	if tree.where == "" {
		return
	}
	file := tree.anyFile(func(file *inventedFile) bool {
		return file.photo != "" && file.seen && file.recognised && !file.moved && file.overtaken == 0
	})
	if file == nil {
		return
	}
	tree.note("trash %s in the gallery", file.path)
	tree.g.setTrashed(tree.t, file.photo, true)
	file.restore = tree.discard(file.path)
	delete(tree.files, file.path)
	tree.trashed = append(tree.trashed, file)
}

func (tree *inventedTree) untrash() {
	if len(tree.trashed) == 0 {
		return
	}
	file := tree.trashed[0]
	folder := path.Dir(file.path)
	if tree.files[file.path] != nil || (folder != "/" && !tree.folders[folder]) {
		return
	}
	tree.note("take %s out of the trash of the gallery", file.path)
	tree.trashed = tree.trashed[1:]
	file.restore()
	tree.g.setTrashed(tree.t, file.photo, false)
	tree.files[file.path] = file
}

// goAway unplugs the drive or stops Nextcloud. Another drive may take its place.
func (tree *inventedTree) goAway() {
	if tree.away {
		tree.comeBack()
		return
	}
	tree.away = true
	tree.note("the source goes away")
	if tree.where != "" {
		return
	}
	tree.must(errors.Join(os.Rename(tree.g.folder, tree.g.folder+"-away"), os.Mkdir(tree.g.folder, 0o700)))
	// Nobody can tell that it is another one if there was no photo.
	known := tree.anyFile(func(file *inventedFile) bool { return file.seen })
	if known != nil && tree.random.IntN(2) == 0 {
		tree.note("another drive takes its place")
		for number := range 3 {
			tree.g.save(tree.t, fmt.Sprintf("IMG_%d.jpg", number), strings.Repeat("y", 20+number), 5000+number)
		}
	}
}

func (tree *inventedTree) comeBack() {
	if tree.away {
		tree.note("the source is there again")
		tree.away = false
		if tree.where == "" {
			tree.must(errors.Join(os.RemoveAll(tree.g.folder), os.Rename(tree.g.folder+"-away", tree.g.folder)))
		}
	}
	tree.allow()
}

func (tree *inventedTree) forbid() {
	folder := tree.anyFolder()
	if tree.forbidden != "" {
		tree.allow()
		return
	}
	if folder == "" {
		return
	}
	tree.note("the folder %s cannot be read", folder)
	tree.forbidden = folder
	if tree.where == "" {
		tree.must(os.Chmod(tree.onDisk(folder), 0))
	}
}

func (tree *inventedTree) allow() {
	if tree.forbidden != "" {
		tree.note("the folder %s can be read again", tree.forbidden)
		if tree.where == "" {
			tree.must(os.Chmod(tree.onDisk(tree.forbidden), 0o700))
		}
		tree.forbidden = ""
	}
}

func (tree *inventedTree) event(duringScan bool) {
	tree.busy = duringScan
	defer func() {
		tree.busy = false
		for name, file := range tree.files {
			if tree.forbidden != "" && file.moved && strings.HasPrefix(name, tree.forbidden+"/") {
				file.hidden = true
			}
		}
	}()
	switch number := tree.random.IntN(100); {
	case number < 6:
		tree.goAway()
	case tree.away && tree.where == "":
		return
	case number < 12:
		tree.forbid()
	case tree.forbidden != "" && tree.where == "":
		// Nobody can change what is in that folder either.
		return
	case number < 24:
		tree.put()
	case number < 32:
		tree.edit()
	case number < 42:
		tree.replace()
	case number < 58:
		tree.moveFile()
	case number < 64:
		tree.swap()
	case number < 70:
		tree.mkdir()
	case number < 76:
		tree.moveFolder()
	case number < 82:
		tree.removeFile()
	case number < 85:
		tree.removeFolder()
	case number < 90:
		tree.restore()
	case number < 94:
		tree.upload()
	case number < 97:
		tree.trash()
	default:
		tree.untrash()
	}
}

// Scans.

func (tree *inventedTree) run(ctx context.Context) {
	tree.t.Helper()
	tree.g.exec(tree.t, `UPDATE carlina.source_bindings SET next_scan_at = clock_timestamp() WHERE source_binding_id = $1::uuid`, tree.sourceID)
	var complaints strings.Builder
	if err := tree.g.sources.RunScans(context.WithValue(ctx, scanning{}, true), time.Millisecond, true, &complaints); err != nil || complaints.Len() > 0 {
		tree.t.Fatalf("scan: %v %s", err, &complaints)
	}
}

func (tree *inventedTree) scan() {
	tree.t.Helper()
	tree.note("a scan")
	tree.run(tree.t.Context())
	tree.check()
}

// disturbedScan is killed at some point, or finds that something happens while
// it is under way, or both.
func (tree *inventedTree) disturbedScan() {
	tree.t.Helper()
	ctx, cancel := context.WithCancel(tree.t.Context())
	defer cancel()
	kind := tree.random.IntN(3)
	if kind != 0 {
		tree.killer.commits, tree.killer.before = 1+tree.random.IntN(12), tree.random.IntN(2) == 0
		tree.killer.kill = cancel
	}
	events := 0
	if kind != 1 {
		events = 1 + tree.random.IntN(3)
	}
	tree.killer.disturb = func() {
		if events > 0 && !tree.busy {
			events--
			tree.event(true)
		}
	}
	tree.killer.chance = func() bool { return tree.random.IntN(6) == 0 }
	tree.note("a scan that is killed (%t) after %d transactions, with %d events", kind != 0, tree.killer.commits, events)
	tree.run(ctx)
	tree.killer.kill, tree.killer.disturb = nil, nil
	tree.check()
}

type databasePhoto struct {
	ID         string
	Path       string
	Bytes      int64
	ModifiedAt time.Time
	Active     bool
	Trashed    bool
}

func (tree *inventedTree) database() map[string]databasePhoto {
	tree.t.Helper()
	rows, err := tree.g.pool.Query(tree.t.Context(), `
		SELECT source_object_id::text, path, content_length, modified_at, state = 'active', mutation_state = 'trashed'
		FROM carlina.source_objects WHERE source_binding_id = $1::uuid`, tree.sourceID)
	tree.must(err)
	photos, err := pgx.CollectRows(rows, pgx.RowToStructByPos[databasePhoto])
	tree.must(err)
	byID := make(map[string]databasePhoto, len(photos))
	for _, photo := range photos {
		if tree.where != "" {
			photo.Path = strings.TrimPrefix(photo.Path, cloudFolder)
		}
		byID[photo.ID] = photo
	}
	return byID
}

// check is true at any time.
func (tree *inventedTree) check() {
	tree.t.Helper()
	photos := tree.database()
	for _, name := range slices.Sorted(maps.Keys(tree.files)) {
		file := tree.files[name]
		if file.photo == "" || !file.seen || file.overtaken > 1 || file.hidden || photos[file.photo].Active {
			continue
		}
		tree.t.Fatalf("the photo of %s is gone, although its file is there", name)
	}
	for _, file := range tree.trashed {
		if photo := photos[file.photo]; !photo.Trashed || !photo.Active || photo.Path != file.path {
			tree.t.Fatalf("a scan changed the photo in the trash: %+v", photo)
		}
	}
}

// settle looks through the source in peace. Then the database equals the tree.
func (tree *inventedTree) settle() {
	tree.t.Helper()
	tree.scan()
	photos := tree.database()
	byPath := make(map[string]databasePhoto)
	for _, photo := range photos {
		if photo.Active && !photo.Trashed {
			if other, exists := byPath[photo.Path]; exists {
				tree.t.Fatalf("two photos are at %s: %s and %s", photo.Path, photo.ID, other.ID)
			}
			byPath[photo.Path] = photo
		}
	}
	lost := map[string]bool{}
	for name, file := range tree.files {
		lost[name] = tree.hasLostItsPhoto(file, photos)
	}
	for _, name := range slices.Sorted(maps.Keys(tree.files)) {
		file := tree.files[name]
		photo, exists := byPath[name]
		delete(byPath, name)
		if !exists || photo.Bytes != int64(len(jpegHeader+file.content)) || !photo.isOf(file) {
			tree.t.Fatalf("the photo of %s is %+v (found: %t), want %d bytes of the minute %d", name, photo, exists, len(jpegHeader+file.content), file.age)
		}
		if file.photo != "" && file.photo != photo.ID && !file.hidden && !lost[name] {
			tree.t.Fatalf("%s is another photo now: %s, not %s", name, photo.ID, file.photo)
		}
		file.photo = photo.ID
		file.seen, file.recognised, file.moved, file.edited, file.hidden, file.overtaken = true, true, false, false, false, 0
	}
	if len(byPath) > 0 {
		tree.t.Fatalf("there are photos without a file: %+v", byPath)
	}
	rows, err := tree.g.pool.Query(tree.t.Context(), `
		SELECT path FROM carlina.source_folders WHERE source_binding_id = $1::uuid AND parent_id IS NOT NULL ORDER BY path`, tree.sourceID)
	tree.must(err)
	folders, err := pgx.CollectRows(rows, pgx.RowTo[string])
	tree.must(err)
	if tree.where != "" {
		for index := range folders {
			folders[index] = strings.TrimPrefix(folders[index], cloudFolder)
		}
	}
	if want := slices.Sorted(maps.Keys(tree.folders)); !slices.Equal(folders, want) {
		tree.t.Fatalf("the folders are %v, want %v", folders, want)
	}
	tree.known, tree.hadBadAnswer = maps.Clone(tree.folders), false
	for _, file := range tree.deleted {
		if photo := photos[file.photo]; photo.Active || !photo.isOf(file) {
			file.photo = "" // another file with its name has taken it over
		}
	}
}

// isOf says whether a photo shows a file as it is. No two files have the same time.
func (photo databasePhoto) isOf(file *inventedFile) bool {
	return photo.ModifiedAt.Equal(photoTime.Add(time.Duration(file.age) * time.Minute))
}

// hasLostItsPhoto is true for a file that comes back from the trash and finds its photo with
// another one, which somebody has saved where it was before. That one is gone again, or had
// no photo of its own, or has lost it in the same way. Two files that only exchange their
// photos are wrong.
func (tree *inventedTree) hasLostItsPhoto(file *inventedFile, photos map[string]databasePhoto) bool {
	for asked := map[*inventedFile]bool{}; !asked[file]; {
		asked[file] = true
		photo := photos[file.photo]
		other := tree.files[photo.Path]
		if !file.seen && !photo.Active {
			return !photo.isOf(file)
		}
		if file.seen || other == nil || other == file {
			return false
		}
		if other.photo == "" || other.photo == file.photo || other.hidden {
			return true
		}
		file = other
	}
	return false
}

// killer ends a scan before or after one of its transactions.
type killer struct {
	commits int
	before  bool
	kill    context.CancelFunc
	// disturb happens after some transactions.
	disturb func()
	chance  func() bool
}

type committing struct{}

func (killer *killer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, query pgx.TraceQueryStartData) context.Context {
	if query.SQL != "commit" || ctx.Value(scanning{}) == nil {
		return ctx
	}
	if killer.kill != nil {
		if killer.commits--; killer.commits == 0 && killer.before {
			killer.kill()
		}
	}
	return context.WithValue(ctx, committing{}, true)
}

func (killer *killer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, commit pgx.TraceQueryEndData) {
	if ctx.Value(committing{}) == nil || commit.Err != nil { // it still has its locks
		return
	}
	if killer.kill != nil && killer.commits == 0 {
		killer.kill()
	}
	if killer.disturb != nil && killer.chance() {
		killer.disturb()
	}
}

// scanning marks the context of a scan, whose transactions count.
type scanning struct{}
