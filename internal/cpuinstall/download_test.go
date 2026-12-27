package cpuinstall

import (
	"bytes"
	"net/http"
	"net/netip"
	"testing"

	openclipassets "github.com/lukaszliniewicz/carlina-gallery/services/openclip"
)

func TestEmbeddedProfileAndSourceIdentity(t *testing.T) {
	p, e := loadPayload()
	if e != nil {
		t.Fatal(e)
	}
	if len(p.profile.Wheels) != 40 || len(p.profile.ModelFiles) != 5 || len(p.sources) != 2 || p.profile.ModelConfigSHA256 != "89d451d832e11347ce68702b6711e838732d4f4e34621bcbf7f18ab5b0c08a56" {
		t.Fatal("wrong embedded profile")
	}
	if p.profile.downloadBytes() < 1500000000 || !validDigest(p.manifestDigest) || !validDigest(p.sourceDigest) {
		t.Fatal("invalid identity")
	}
	b := append([]byte(nil), p.sources["service/carlina_openclip/server.py"]...)
	p.sources["service/carlina_openclip/server.py"] = append(b, '\n')
	if digestSources(p.sources) == p.sourceDigest {
		t.Fatal("source digest missed drift")
	}
}
func TestMalformedProfileIsRejected(t *testing.T) {
	good, e := openclipassets.Files.ReadFile("ubuntu-cpu-artifacts.json")
	if e != nil {
		t.Fatal(e)
	}
	cases := [][]byte{[]byte("{"), append(append([]byte(nil), good...), []byte("{}")...), bytes.Replace(good, []byte(`"version": 1`), []byte(`"version": 2`), 1), bytes.Replace(good, []byte("https://files.pythonhosted.org/"), []byte("http://127.0.0.1/"), 1), bytes.Replace(good, []byte(`"wheels":`), []byte(`"extra":true,"wheels":`), 1)}
	for _, b := range cases {
		if _, e = decodeProfile(b); e != ErrProfile {
			t.Fatal("malformed profile accepted")
		}
	}
}
func TestTrustedURLAndPublicAddresses(t *testing.T) {
	for _, s := range []string{"https://files.pythonhosted.org/a", "https://download-r2.pytorch.org/a", "https://huggingface.co/a", "https://cas-bridge.xethub.hf.co/a?signature=opaque", "https://us.aws.cdn.hf.co/a"} {
		if !trustedURL(s) {
			t.Fatalf("trusted host refused")
		}
	}
	for _, s := range []string{"http://huggingface.co/a", "https://huggingface.co.evil.invalid/a", "https://huggingface.co@127.0.0.1/a", "https://huggingface.co:444/a", "https://localhost/a", "https://127.0.0.1/a", "https://evil.invalid/a", "https://us.aws.cdn.hf.co.evil.invalid/a", "https://huggingface.co/a#fragment"} {
		if trustedURL(s) {
			t.Fatal("unsafe URL accepted")
		}
	}
	for _, s := range []string{"127.0.0.1", "10.0.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "0.1.2.3", "::1", "fc00::1", "fe80::1", "::ffff:127.0.0.1"} {
		if publicAddress(netip.MustParseAddr(s)) {
			t.Fatal("private endpoint accepted")
		}
	}
	if !publicAddress(netip.MustParseAddr("8.8.8.8")) {
		t.Fatal("public endpoint refused")
	}
}
func TestRedirectPolicyAndNoAmbientProxy(t *testing.T) {
	client := downloadClient()
	defer client.CloseIdleConnections()
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil || client.Timeout <= 0 {
		t.Fatal("ambient or unbounded transport")
	}
	for _, raw := range []string{"http://huggingface.co/a", "https://127.0.0.1/a", "https://user:secret@huggingface.co/a"} {
		req, e := http.NewRequest(http.MethodGet, raw, nil)
		if e != nil {
			t.Fatal(e)
		}
		if e = client.CheckRedirect(req, nil); e != ErrDownload {
			t.Fatal("redirect accepted")
		}
	}
	req, e := http.NewRequest(http.MethodGet, "https://us.aws.cdn.hf.co/a", nil)
	if e != nil {
		t.Fatal(e)
	}
	if e = client.CheckRedirect(req, make([]*http.Request, 5)); e != nil {
		t.Fatal("fifth redirect refused")
	}
	if e = client.CheckRedirect(req, make([]*http.Request, 6)); e != ErrDownload {
		t.Fatal("unbounded redirects")
	}
}
