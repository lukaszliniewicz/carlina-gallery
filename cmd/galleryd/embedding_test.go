package main

import (
	"os"
	"strings"
	"testing"
)

func TestCommandsCheckTheEncryptionKeyBeforeItsConsumers(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"main.go", "embedding.go", "worker.go", "doctor_embeddings.go"} {
		contents, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(contents), "identity.LoadCredentialCipher(") {
			t.Fatalf("%s loads the encryption key without checking it", name)
		}
	}

	embeddingSource, err := os.ReadFile("embedding.go")
	if err != nil {
		t.Fatal(err)
	}
	assertGallerydSourceOrder(t, string(embeddingSource),
		"database.RequireCurrent(",
		"encryptionkey.Load(",
		"aisettings.New(",
	)

	workerSource, err := os.ReadFile("worker.go")
	if err != nil {
		t.Fatal(err)
	}
	sourceWorker := gallerydFunctionSource(t, string(workerSource), "func runSourceWorker(", "func runMediaWorkerBatches(")
	for _, call := range []string{
		"encryptionkey.Load(",
		"jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})",
	} {
		if count := strings.Count(sourceWorker, call); count != 1 {
			t.Fatalf("source worker %s count = %d, want exactly one", call, count)
		}
	}
	if strings.Contains(sourceWorker, "nextcloud.NewClient(") {
		t.Fatal("source worker retains a raw Nextcloud client construction")
	}
	if count := strings.Count(sourceWorker, "nextcloud.NewServers("); count != 1 {
		t.Fatalf("source worker nextcloud.NewServers count = %d, want exactly one", count)
	}
	assertGallerydSourceOrder(t, sourceWorker,
		"encryptionkey.Load(",
		"jobs.New(pool, jobs.Options{LeaseDuration: *jobTimeout + time.Minute})",
		"identity.NewWithOptions(",
		"nextcloud.NewServers(",
		"gallerysource.NewRepository(",
		"gallerysource.NewCoordinatorWithOptions(sourceRepository, identityRepository, nextcloudServers, options)",
	)
	mediaWorker := gallerydFunctionSource(t, string(workerSource), "func runMediaWorker(", "func runSourceWorker(")
	if strings.Contains(mediaWorker, "encryptionkey.Load(") {
		t.Fatal("the media worker needs no encryption key")
	}
}

func assertGallerydSourceOrder(t *testing.T, source string, calls ...string) {
	t.Helper()
	from := 0
	for _, call := range calls {
		index := strings.Index(source[from:], call)
		if index < 0 {
			t.Fatalf("source does not contain %q", call)
		}
		from += index + len(call)
	}
}

func gallerydFunctionSource(t *testing.T, source, start, end string) string {
	t.Helper()
	startIndex := strings.Index(source, start)
	if startIndex < 0 {
		t.Fatalf("source does not contain function start %q", start)
	}
	endIndex := strings.Index(source[startIndex:], end)
	if endIndex < 0 {
		t.Fatalf("source does not contain function end %q", end)
	}
	return source[startIndex : startIndex+endIndex]
}
