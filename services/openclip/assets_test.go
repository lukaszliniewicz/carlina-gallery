package openclipassets

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInstallerAssetsAreEmbedded(t *testing.T) {
	b, e := Files.ReadFile("ubuntu-cpu-artifacts.json")
	if e != nil {
		t.Fatal(e)
	}
	var p struct {
		Wheels []json.RawMessage `json:"wheels"`
		Models []json.RawMessage `json:"model_files"`
	}
	if json.Unmarshal(b, &p) != nil || len(p.Wheels) != 40 || len(p.Models) != 5 {
		t.Fatal("unexpected reviewed artifact count")
	}
	for _, n := range []string{"__init__.py", "server.py"} {
		b, e := Files.ReadFile("src/carlina_openclip/" + n)
		if e != nil || len(b) == 0 {
			t.Fatal("missing source")
		}
		if n == "server.py" && !strings.Contains(string(b), "if __name__ == \"__main__\":") {
			t.Fatal("script entrypoint missing")
		}
	}
}
