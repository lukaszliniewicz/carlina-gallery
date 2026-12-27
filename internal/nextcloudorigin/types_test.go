package nextcloudorigin

import "testing"

func TestNormalizeCanonicalOrigin(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{name: "lower case and default port", raw: "HTTPS://B\u00fccher.example:443/", want: "https://xn--bcher-kva.example", ok: true},
		{name: "ipv6", raw: "https://[2001:DB8::1]:8443", want: "https://[2001:db8::1]:8443", ok: true},
		{name: "ipv4", raw: "https://127.0.0.1", want: "https://127.0.0.1", ok: true},
		{name: "path rejected", raw: "https://cloud.example.test/remote.php", ok: false},
		{name: "credentials rejected", raw: "https://user@cloud.example.test", ok: false},
		{name: "query rejected", raw: "https://cloud.example.test/?x=1", ok: false},
		{name: "fragment rejected", raw: "https://cloud.example.test/#x", ok: false},
		{name: "http rejected", raw: "http://localhost", ok: false},
		{name: "zone rejected", raw: "https://[fe80::1%25eth0]", ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeCanonicalOrigin(test.raw)
			if test.ok {
				if err != nil || got != test.want || !ValidCanonicalOrigin(got) {
					t.Fatalf("NormalizeCanonicalOrigin(%q) = %q, %v; want %q", test.raw, got, err, test.want)
				}
			} else if err == nil || got != "" {
				t.Fatalf("NormalizeCanonicalOrigin(%q) = %q, %v; want rejection", test.raw, got, err)
			}
		})
	}
}

func TestDefinitionDigestIsExact(t *testing.T) {
	t.Parallel()
	digest, err := DefinitionDigest("https://cloud.example.test", NetworkPublic)
	if err != nil || digest != "c4fc5e8a6b70f51f2bbdaaf59b4b141efed5d4beba73cd65d5e24a7ad3a34174" {
		t.Fatalf("DefinitionDigest() = %q, %v", digest, err)
	}
	if _, err := DefinitionDigest("https://cloud.example.test/", NetworkPublic); err == nil {
		t.Fatal("noncanonical slash unexpectedly accepted")
	}
}

func TestAuthorityDigestAcceptsPausedLifecycle(t *testing.T) {
	t.Parallel()
	digest, err := DefinitionDigest("https://cloud.example.test", NetworkPublic)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authorityDigest([]Origin{{
		ID:                  "00000000-0000-4000-8000-000000000001",
		RevisionID:          "00000000-0000-4000-8000-000000000002",
		LifecycleRevisionID: "00000000-0000-4000-8000-000000000003",
		LifecycleGeneration: 1,
		CanonicalOrigin:     "https://cloud.example.test", NetworkPolicy: NetworkPublic,
		State: LifecyclePaused, ValidationState: ValidationUnvalidated, DefinitionDigest: digest,
	}}); err != nil {
		t.Fatalf("paused authority digest: %v", err)
	}
}

func TestLifecycleBindingAcceptsPausedBootstrapAsReadableButNotDeliverable(t *testing.T) {
	t.Parallel()
	if !validLifecycleBinding(LifecyclePaused, ValidationBootstrap, nil, nil, nil, nil) {
		t.Fatal("paused bootstrap lifecycle was rejected as structurally invalid")
	}
}

func TestLifecycleBindingRetainsRetiredBootstrapAndDependencyBlocking(t *testing.T) {
	t.Parallel()
	if !validLifecycleBinding(LifecycleRetired, ValidationBootstrap, nil, nil, nil, nil) {
		t.Fatal("retired bootstrap history was rejected")
	}
	if (OriginDependencies{}).Blocked() {
		t.Fatal("empty dependencies unexpectedly block")
	}
	if !(OriginDependencies{PendingLoginFlow: true}).Blocked() || !(OriginDependencies{CurrentRuntime: true}).Blocked() {
		t.Fatal("live login flow or current runtime did not block retirement")
	}
}

func TestFenceValidationRejectsIncompleteOrIneligibleAuthority(t *testing.T) {
	t.Parallel()
	digest, err := DefinitionDigest("https://cloud.example.test", NetworkPublic)
	if err != nil {
		t.Fatal(err)
	}
	valid := Fence{
		OriginID:              "00000000-0000-4000-8000-000000000001",
		OriginRevisionID:      "00000000-0000-4000-8000-000000000002",
		LifecycleRevisionID:   "00000000-0000-4000-8000-000000000003",
		LifecycleGeneration:   7,
		AuthorityGeneration:   11,
		AuthorityGenerationID: "00000000-0000-4000-8000-000000000004",
		AuthorityDigest:       digest,
		DefinitionDigest:      digest,
		CanonicalOrigin:       "https://cloud.example.test",
		NetworkPolicy:         NetworkPublic,
		State:                 LifecycleActive,
		ValidationState:       ValidationValidated,
	}
	if !validFence(valid) || !admittedFence(valid, false) {
		t.Fatal("validated active fence was rejected")
	}
	bootstrap := valid
	bootstrap.ValidationState = ValidationBootstrap
	if !validFence(bootstrap) || admittedFence(bootstrap, false) || !admittedFence(bootstrap, true) {
		t.Fatal("bootstrap fence admission was not tied to exact legacy equivalence")
	}
	paused := valid
	paused.State = LifecyclePaused
	if validFence(paused) || admittedFence(paused, false) {
		t.Fatal("paused fence was admitted")
	}
}
